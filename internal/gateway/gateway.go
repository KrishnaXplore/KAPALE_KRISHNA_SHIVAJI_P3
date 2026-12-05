package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"p3/internal/control"
	"p3/internal/httpapi"
	"p3/internal/observability"
	"p3/internal/postgres"
	"p3/internal/pricing"
)

// Gateway authenticates, authorises, rate-limits, stamps and routes.
type Gateway struct {
	DB       *postgres.DB
	Creds    *Credentials
	SSO      *Verifier // marketing users (roles claim)
	Customer *Verifier // X-Customer-Token
	Replicas []string  // base URLs
	Kid      string    // HMAC key ID used to sign
	Key      []byte
	Limits   struct{ Service, User Limit }
	FourEyes bool
	Now      func() time.Time // default time.Now
	// Probe is the readiness probe interval (default 1 s); PointerPoll the
	// active-pointer backstop poll (default 5 s); PrepareTimeout bounds each
	// replica's prepare (default 10 s).
	Probe, PointerPoll, PrepareTimeout time.Duration
	// Transport is the keep-alive pool to the replicas (default: one sized
	// for the expected concurrency).
	Transport http.RoundTripper
	Obs       *observability.Registry
	Draining  *atomic.Bool

	client  *http.Client
	limiter RateLimiter
	ready   []atomic.Bool
	next    atomic.Uint64
	active  atomic.Pointer[postgres.Active]
	pubMu   sync.Mutex // one publish orchestration at a time
	control *control.Service
}

// NewTransport is the keep-alive pool to the replicas.
func NewTransport() *http.Transport {
	return &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   false,
	}
}

// Start loads the active pointer, probes replicas, and keeps both current.
func (g *Gateway) Start(ctx context.Context) error {
	if g.Now == nil {
		g.Now = time.Now
	}
	if g.Transport == nil {
		g.Transport = NewTransport()
	}
	if g.Limits.Service.Rate == 0 {
		g.Limits.Service = ServiceLimit
	}
	if g.Limits.User.Rate == 0 {
		g.Limits.User = UserLimit
	}
	g.client = &http.Client{Transport: g.Transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	g.ready = make([]atomic.Bool, len(g.Replicas))
	g.control = &control.Service{DB: g.DB, FourEyes: g.FourEyes}
	if err := g.refreshPointer(ctx); err != nil && !errors.Is(err, postgres.ErrNoActive) {
		return err
	}
	g.probeAll(ctx)
	go g.every(ctx, cmp(g.Probe, time.Second), g.probeAll)
	go g.every(ctx, cmp(g.PointerPoll, 5*time.Second), func(ctx context.Context) {
		if err := g.refreshPointer(ctx); err != nil && !errors.Is(err, postgres.ErrNoActive) && ctx.Err() == nil {
			slog.Warn("active pointer poll failed", "err", err)
		}
	})
	return nil
}

func cmp(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func (g *Gateway) every(ctx context.Context, d time.Duration, f func(context.Context)) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f(ctx)
		}
	}
}

// refreshPointer re-reads active_pointer; the pointer only moves forward.
func (g *Gateway) refreshPointer(ctx context.Context) error {
	a, err := g.DB.ActivePointer(ctx)
	if err != nil {
		return err
	}
	for {
		cur := g.active.Load()
		if cur != nil && cur.Epoch >= a.Epoch {
			return nil
		}
		if g.active.CompareAndSwap(cur, &a) {
			return nil
		}
	}
}

func (g *Gateway) probeAll(ctx context.Context) {
	var wg sync.WaitGroup
	for i, base := range g.Replicas {
		wg.Add(1)
		go func(i int, base string) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(pctx, http.MethodGet, base+"/readyz", nil)
			resp, err := g.client.Do(req)
			ok := err == nil && resp.StatusCode == http.StatusOK
			if resp != nil {
				io.Copy(io.Discard, resp.Body) //nolint:errcheck
				resp.Body.Close()
			}
			g.ready[i].Store(ok)
		}(i, base)
	}
	wg.Wait()
}

// ReadyReplicas reports which replicas passed the last probe.
func (g *Gateway) ReadyReplicas() []bool {
	out := make([]bool, len(g.ready))
	for i := range g.ready {
		out[i] = g.ready[i].Load()
	}
	return out
}

// Active is the admission version pointer.
func (g *Gateway) Active() *postgres.Active { return g.active.Load() }

// policy is one public route: who may call it and how it is forwarded.
type policy struct {
	pattern string
	roles   []string
	retry   retryKind
	stamp   bool // POST /quotes
	local   func(w http.ResponseWriter, r *http.Request, p *httpapi.Principal, body []byte)
}

type retryKind int

const (
	retryNone       retryKind = iota
	retryQuote                // once, on a connection failure or 503 not_ready, same stamp
	retryIdempotent           // once, on a connection failure (no response), same Idempotency-Key
)

func (g *Gateway) policies() []policy {
	return []policy{
		{pattern: "POST /quotes", roles: []string{httpapi.RoleCheckout}, retry: retryQuote, stamp: true},
		{pattern: "GET /quotes/{id}/replay", roles: []string{httpapi.RoleCheckout, httpapi.RoleAdmin}, retry: retryQuote},
		{pattern: "POST /quotes/{id}/redeem", roles: []string{httpapi.RoleCheckout}, retry: retryIdempotent},
		{pattern: "POST /orders/{id}/refunds", roles: []string{httpapi.RoleCheckout, httpapi.RoleRefundBr, httpapi.RoleRefundAny}, retry: retryIdempotent},
		{pattern: "POST /control/drafts", roles: []string{httpapi.RoleEditor}},
		{pattern: "PUT /control/drafts/{id}", roles: []string{httpapi.RoleEditor}},
		{pattern: "GET /control/drafts/{id}", roles: []string{httpapi.RoleEditor, httpapi.RolePublisher}, retry: retryQuote},
		{pattern: "POST /control/drafts/{id}/validate", roles: []string{httpapi.RoleEditor}, retry: retryQuote},
		{pattern: "POST /control/drafts/{id}/simulate", roles: []string{httpapi.RoleEditor}},
		{pattern: "POST /control/drafts/{id}/publish", roles: []string{httpapi.RolePublisher}, local: g.publish},
		{pattern: "POST /control/revocations/{rule_id}", roles: []string{httpapi.RoleEmergency}, retry: retryIdempotent},
		{pattern: "GET /control/versions", roles: []string{httpapi.RoleEditor, httpapi.RolePublisher}, retry: retryQuote},
		{pattern: "GET /control/versions/{kind}/{v}", roles: []string{httpapi.RoleEditor, httpapi.RolePublisher}, retry: retryQuote},
		{pattern: "GET /control/audit", roles: []string{httpapi.RoleAdmin}, retry: retryQuote},
		{pattern: "POST /control/credentials", roles: []string{httpapi.RoleAdmin}},
		{pattern: "POST /control/credentials/{kid}/rotate", roles: []string{httpapi.RoleAdmin}},
		{pattern: "DELETE /control/credentials/{kid}", roles: []string{httpapi.RoleAdmin}, retry: retryIdempotent},
	}
}

// Routes lists the gateway's public routes (the OpenAPI test).
func (g *Gateway) Routes() []string {
	out := []string{"GET /healthz", "GET /readyz"}
	for _, p := range g.policies() {
		out = append(out, p.pattern)
	}
	return out
}

// Handler is the public API.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpapi.WriteRaw(w, http.StatusOK, []byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if (g.Draining != nil && g.Draining.Load()) || g.Active() == nil || !slices.Contains(g.ReadyReplicas(), true) {
			httpapi.WriteError(w, r, httpapi.ErrNotReady)
			return
		}
		httpapi.WriteRaw(w, http.StatusOK, []byte(`{"status":"ready"}`))
	})
	for _, pol := range g.policies() {
		pol := pol
		mux.HandleFunc(pol.pattern, func(w http.ResponseWriter, r *http.Request) { g.serve(w, r, pol) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteError(w, r, &httpapi.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "no such route"})
	})
	return mux
}

type statusRecorder struct {
	http.ResponseWriter
	status   int
	code     string
	unmapped bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) SetErrorCode(code string, unmapped bool) {
	sr.code = code
	sr.unmapped = unmapped
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, pol policy) {
	active := g.Obs.Active()
	var start time.Time
	if active {
		start = time.Now()
		rec := statusRecorder{ResponseWriter: w, status: http.StatusOK}
		w = &rec
		defer func() {
			g.Obs.StageEndToEnd.Observe(time.Since(start))
			code := rec.code
			if code == "" {
				if rec.status >= 400 {
					code = strconv.Itoa(rec.status)
				} else {
					code = "ok"
				}
			}
			g.Obs.HTTPResponses.Inc(pol.pattern, strconv.Itoa(rec.status), code)
			if rec.unmapped {
				g.Obs.UnmappedErrors.Add(1)
			}
		}()
	}
	p, err := g.authenticate(r)
	if err != nil {
		httpapi.WriteError(w, r, err)
		return
	}
	lim := g.Limits.Service
	if strings.HasPrefix(p.ID, "user:") {
		lim = g.Limits.User
	}
	if ok, wait := g.limiter.Allow(p.ID, lim, g.Now()); !ok {
		if active {
			class := "service"
			if strings.HasPrefix(p.ID, "user:") {
				class = "user"
			}
			g.Obs.RateLimited.Inc(class)
			if sr, ok := w.(*statusRecorder); ok {
				sr.code = "rate_limited"
			}
		}
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int((wait+time.Second-1)/time.Second))))
		httpapi.WriteJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]string{"code": "rate_limited", "message": "rate limit exceeded"}})
		return
	}
	allowed := false
	for _, role := range pol.roles {
		allowed = allowed || p.Has(role)
	}
	if !allowed {
		httpapi.WriteError(w, r, httpapi.ErrForbidden)
		return
	}
	limit := int64(httpapi.MaxBody)
	if strings.HasPrefix(pol.pattern, "POST /control/drafts") || strings.HasPrefix(pol.pattern, "PUT /control/drafts") {
		limit = httpapi.MaxDraftBody
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		httpapi.WriteError(w, r, &httpapi.APIError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "unreadable body"})
		return
	}
	if int64(len(body)) > limit {
		httpapi.WriteError(w, r, &httpapi.APIError{Status: http.StatusRequestEntityTooLarge, Code: "payload_too_large", Message: "request body too large"})
		return
	}
	if pol.local != nil {
		if active {
			g.Obs.StageGatewayAdmit.Observe(time.Since(start))
		}
		pol.local(w, r, p, body)
		return
	}
	hdr := http.Header{}
	for _, k := range []string{"Content-Type", httpapi.HeaderIdempotency, "Accept"} {
		if v := r.Header.Get(k); v != "" {
			hdr.Set(k, v)
		}
	}
	tp := r.Header.Get(observability.TraceparentHeader)
	if tp == "" {
		tp = observability.NewTraceparent()
	}
	hdr.Set(observability.TraceparentHeader, tp)
	if pol.stamp {
		if err := g.stampQuote(hdr, p, r.Header.Get(httpapi.HeaderIdempotency)); err != nil {
			httpapi.WriteError(w, r, err)
			return
		}
	}
	httpapi.SetPrincipal(hdr, p)
	if active {
		g.Obs.StageGatewayAdmit.Observe(time.Since(start))
	}
	g.forward(w, r, pol.retry, r.Method, r.URL.EscapedPath(), r.URL.RawQuery, hdr, body)
}

// authenticate builds the principal from the bearer token (service token or
// SSO JWT) and the optional verified customer token.
func (g *Gateway) authenticate(r *http.Request) (*httpapi.Principal, error) {
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || tok == "" {
		return nil, fmt.Errorf("%w: bearer token required", ErrUnauthenticated)
	}
	p := &httpapi.Principal{}
	if strings.HasPrefix(tok, "p3s_") {
		c, err := g.Creds.Authenticate(tok)
		if err != nil {
			return nil, err
		}
		p.ID, p.CredentialID = "svc:"+c.Service, c.CredentialID
		for _, sc := range c.Scopes {
			k, v, _ := strings.Cut(sc, ":")
			switch k {
			case "role":
				p.Roles = append(p.Roles, v)
			case "branch":
				p.Branch = v
			case "channel":
				p.Channel = v
			}
		}
	} else {
		if g.SSO == nil {
			return nil, fmt.Errorf("%w: no SSO issuer configured", ErrUnauthenticated)
		}
		c, err := g.SSO.Verify(r.Context(), tok)
		if err != nil {
			return nil, err
		}
		p.ID, p.Roles = "user:"+c.Sub, c.Roles
	}
	slices.Sort(p.Roles)
	p.Roles = slices.Compact(p.Roles)
	p.Scope = p.ID
	if ct := r.Header.Get("X-Customer-Token"); ct != "" {
		if g.Customer == nil {
			return nil, fmt.Errorf("%w: no customer issuer configured", ErrUnauthenticated)
		}
		c, err := g.Customer.Verify(r.Context(), ct)
		if err != nil {
			return nil, err
		}
		p.Customer = c.Sub
	}
	return p, nil
}

// stampQuote sets the stamp once: request ID from the caller's
// Idempotency-Key (or a fresh one), the active versions, now.
func (g *Gateway) stampQuote(h http.Header, p *httpapi.Principal, key string) error {
	a := g.Active()
	if a == nil {
		return httpapi.ErrNotReady
	}
	rid := ""
	if key != "" {
		if _, e := httpapi.IdempotencyKey(http.Header{httpapi.HeaderIdempotency: {key}}); e != nil {
			return e
		}
		sum := sha256.Sum256([]byte(key))
		rid = "k:" + hex.EncodeToString(sum[:16])
	} else {
		rid = "g:" + newRequestID()
	}
	h.Set(httpapi.HeaderRequestID, rid)
	h.Set(httpapi.HeaderRuleVersion, strconv.FormatInt(a.RuleVersion, 10))
	h.Set(httpapi.HeaderCatalog, strconv.FormatInt(a.CatalogVersion, 10))
	h.Set(httpapi.HeaderSemantics, strconv.Itoa(pricing.SemanticsV1))
	h.Set(httpapi.HeaderSearch, strconv.Itoa(pricing.DefaultSearchVersion))
	h.Set(httpapi.HeaderWorkBudget, strconv.Itoa(pricing.DefaultWorkBudget))
	h.Set(httpapi.HeaderEvaluatedAt, g.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano))
	return nil
}

// pick returns ready replicas in round-robin order (all replicas if none is
// ready, so a probe gap does not refuse traffic).
func (g *Gateway) pick() []int {
	n := len(g.Replicas)
	start := int(g.next.Add(1)) % n
	var ready, rest []int
	for k := 0; k < n; k++ {
		i := (start + k) % n
		if g.ready[i].Load() {
			ready = append(ready, i)
		} else {
			rest = append(rest, i)
		}
	}
	if len(ready) == 0 {
		return rest
	}
	return ready
}

// forward signs and sends the request to a replica, retrying per kind.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, kind retryKind, method, path, query string, hdr http.Header, body []byte) {
	order := g.pick()
	attempts := 1
	if kind != retryNone && len(order) > 1 {
		attempts = 2
	}
	var lastErr error
	for a := 0; a < attempts; a++ {
		i := order[a%len(order)]
		resp, err := g.send(r.Context(), g.Replicas[i], method, path, query, hdr, body)
		if err != nil {
			lastErr = err
			g.ready[i].Store(false) // until the next probe
			if r.Context().Err() != nil {
				return
			}
			continue // connection failure: no response from this replica
		}
		if kind == retryQuote && resp.StatusCode == http.StatusServiceUnavailable && a+1 < attempts && isNotReady(resp) {
			resp.Body.Close()
			g.ready[i].Store(false)
			continue
		}
		copyResponse(w, resp)
		return
	}
	slog.Warn("no replica answered", "path", path, "err", lastErr)
	httpapi.WriteError(w, r, httpapi.ErrNotReady)
}

func isNotReady(resp *http.Response) bool {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return bytes.Contains(b, []byte(`"not_ready"`))
}

func (g *Gateway) send(ctx context.Context, base, method, path, query string, hdr http.Header, body []byte) (*http.Response, error) {
	u := base + path
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = slices.Clone(v)
	}
	httpapi.Sign(req, body, g.Kid, g.Key, g.Now())
	return g.client.Do(req)
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Content-Length", "Retry-After"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body) //nolint:errcheck // client gone
}

func newRequestID() string {
	var b [16]byte
	if _, err := io.ReadFull(randReader, b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
