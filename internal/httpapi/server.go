package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/observability"
	"p3/internal/postgres"
	"p3/internal/quotes"
)

// SystemGateway is the principal the gateway signs internal calls with.
const SystemGateway = "system:gateway"

// Server is one replica's HTTP handler.
type Server struct {
	Keys     Keys
	DB       *postgres.DB
	Quotes   *quotes.Service
	Checkout *checkout.Service
	Control  *control.Service
	Facts    interface{ Ready() bool } // the facts cache; nil: always ready
	// Workers bounds concurrent quote pricing (default: GOMAXPROCS); a full
	// pool answers 503 retry_later at once.
	Workers  int
	Now      func() time.Time // default time.Now
	Obs      *observability.Registry
	Draining *atomic.Bool

	pool chan struct{}
	mux  *http.ServeMux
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

// Routes lists every route the replica registers (the OpenAPI test checks
// it against docs/openapi.yaml).
func (s *Server) Routes() []string {
	out := make([]string, 0, len(s.routes()))
	for _, r := range s.routes() {
		out = append(out, r.pattern)
	}
	return out
}

type route struct {
	pattern string
	signed  bool
	h       func(w http.ResponseWriter, r *http.Request, p *Principal, body []byte)
}

func (s *Server) routes() []route {
	return []route{
		{"GET /healthz", false, func(w http.ResponseWriter, _ *http.Request, _ *Principal, _ []byte) {
			writeRaw(w, http.StatusOK, []byte(`{"status":"ok"}`))
		}},
		{"GET /readyz", false, s.readyz},
		{"POST /quotes", true, s.createQuote},
		{"GET /quotes/{id}/replay", true, s.replay},
		{"POST /quotes/{id}/redeem", true, s.redeem},
		{"POST /orders/{id}/refunds", true, s.refund},
		{"POST /internal/prepare", true, s.prepare},
		{"POST /control/drafts", true, s.createDraft},
		{"PUT /control/drafts/{id}", true, s.updateDraft},
		{"GET /control/drafts/{id}", true, s.getDraft},
		{"POST /control/drafts/{id}/validate", true, s.validateDraft},
		{"POST /control/drafts/{id}/simulate", true, s.simulateDraft},
		{"POST /control/revocations/{rule_id}", true, s.revoke},
		{"GET /control/versions", true, s.versions},
		{"GET /control/versions/{kind}/{v}", true, s.version},
		{"GET /control/audit", true, s.audit},
		{"POST /control/credentials", true, s.issueCredential},
		{"POST /control/credentials/{kid}/rotate", true, s.rotateCredential},
		{"DELETE /control/credentials/{kid}", true, s.revokeCredential},
	}
}

// Handler builds the mux. Signed routes verify the gateway signature and
// principal before the body is decoded.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	n := s.Workers
	if n <= 0 {
		n = runtime.GOMAXPROCS(0)
	}
	s.pool = make(chan struct{}, n)
	s.mux = http.NewServeMux()
	for _, rt := range s.routes() {
		rt := rt
		s.mux.HandleFunc(rt.pattern, func(w http.ResponseWriter, r *http.Request) {
			if tp := r.Header.Get(observability.TraceparentHeader); tp != "" {
				r = r.WithContext(observability.WithTraceparent(r.Context(), tp))
			}
			active := s.Obs.Active()
			var p *Principal
			if active {
				start := time.Now()
				rec := statusRecorder{ResponseWriter: w, status: http.StatusOK}
				w = &rec
				defer func() {
					dur := time.Since(start)
					s.Obs.StageEndToEnd.Observe(dur)
					code := rec.code
					if code == "" {
						code = "ok"
					}
					s.Obs.HTTPResponses.Inc(rt.pattern, strconv.Itoa(rec.status), code)
					if rec.unmapped {
						s.Obs.UnmappedErrors.Add(1)
					}
					attrs := []slog.Attr{
						slog.String("request_id", r.Header.Get(HeaderRequestID)),
						slog.String("route", rt.pattern),
						slog.Int("status", rec.status),
						slog.String("code", code),
						slog.Duration("duration", dur),
					}
					if p != nil {
						attrs = append(attrs, slog.String("principal", p.ID))
						if p.CredentialID != "" {
							attrs = append(attrs, slog.String("credential_id", p.CredentialID))
						}
					}
					if tp := observability.TraceparentFromContext(r.Context()); tp != "" {
						attrs = append(attrs, slog.String("traceparent", tp))
					}
					if id := r.PathValue("id"); id != "" {
						attrs = append(attrs, slog.String("resource_id", id))
					}
					slog.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
				}()
			}
			limit := MaxBody
			if strings.HasPrefix(rt.pattern, "POST /control/drafts") || strings.HasPrefix(rt.pattern, "PUT /control/drafts") {
				limit = MaxDraftBody
			}
			body, e := readBody(r, limit)
			if e != nil {
				writeError(w, r, e)
				return
			}
			if rt.signed {
				if err := Verify(r, body, s.Keys, s.Now()); err != nil {
					if active {
						s.Obs.SignatureFails.Inc(sigFailReason(err))
					}
					writeError(w, r, err)
					return
				}
				var err error
				if p, err = ReadPrincipal(r.Header); err != nil {
					if active {
						s.Obs.SignatureFails.Inc("principal")
					}
					writeError(w, r, err)
					return
				}
			}
			rt.h(w, r, p, body)
		})
	}
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, errStatus(http.StatusNotFound, "not_found", "no such route"))
	})
	return s.mux
}

func sigFailReason(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "missing"):
		return "missing"
	case strings.Contains(msg, "unknown kid"):
		return "unknown_kid"
	case strings.Contains(msg, "timestamp skew"):
		return "skew"
	case strings.Contains(msg, "mismatch"):
		return "mismatch"
	case strings.Contains(msg, "malformed"):
		return "malformed"
	default:
		return "invalid"
	}
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request, _ *Principal, _ []byte) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	switch {
	case s.Draining != nil && s.Draining.Load():
		writeError(w, r, ErrNotReady)
	case s.Quotes.Store.Active() == nil:
		writeError(w, r, ErrNotReady)
	case s.Facts != nil && !s.Facts.Ready():
		writeError(w, r, ErrNotReady)
	case s.DB.Pool.Ping(ctx) != nil:
		writeError(w, r, ErrNotReady)
	default:
		writeRaw(w, http.StatusOK, []byte(`{"status":"ready"}`))
	}
}

// --- quotes ---

// QuoteBody is POST /quotes: SKU and quantity only; the customer comes
// from the verified customer token, never the body.
type QuoteBody struct {
	Branch  string     `json:"branch"`
	Channel string     `json:"channel"`
	Lines   []LineBody `json:"lines"`
}

// LineBody is one cart line.
type LineBody struct {
	SKU string `json:"sku"`
	Qty int    `json:"qty"`
}

// Cart limits (docs/ALGORITHM.md §4).
const (
	MaxLines   = 100
	MaxLineQty = 99
	MaxUnits   = 500
)

var (
	quoteIDRe = regexp.MustCompile(`^q_[0-9A-HJKMNP-TV-Z]{26}$`)
	orderIDRe = regexp.MustCompile(`^o_[0-9A-HJKMNP-TV-Z]{26}$`)
	draftIDRe = regexp.MustCompile(`^d_[0-9A-HJKMNP-TV-Z]{26}$`)
)

// ValidateCart checks the decoded cart.
func ValidateCart(b *QuoteBody) *APIError {
	if b.Branch == "" || b.Channel == "" {
		return errInvalid("/branch", "branch and channel are required")
	}
	if len(b.Lines) == 0 {
		return errInvalid("/lines", "at least one line is required")
	}
	if len(b.Lines) > MaxLines {
		return errStatus(http.StatusBadRequest, "cart_too_large", "at most 100 lines")
	}
	units := 0
	for i, l := range b.Lines {
		if l.SKU == "" {
			return errInvalid("/lines/"+strconv.Itoa(i)+"/sku", "sku is required")
		}
		if l.Qty <= 0 {
			return errInvalid("/lines/"+strconv.Itoa(i)+"/qty", "qty must be a positive integer")
		}
		if l.Qty > MaxLineQty {
			return errStatus(http.StatusBadRequest, "cart_too_large", "at most 99 per line")
		}
		units += l.Qty
	}
	if units > MaxUnits {
		return errStatus(http.StatusBadRequest, "cart_too_large", "at most 500 units")
	}
	return nil
}

func need(p *Principal, roles ...string) error {
	for _, r := range roles {
		if p.Has(r) {
			return nil
		}
	}
	return ErrForbidden
}

// ReadStamp parses the gateway's stamp headers.
func ReadStamp(h http.Header, scope string) (quotes.Stamp, error) {
	st := quotes.Stamp{CallerScope: scope, RequestID: h.Get(HeaderRequestID)}
	ints := []struct {
		h   string
		dst *int64
	}{{HeaderRuleVersion, &st.RuleVersion}, {HeaderCatalog, &st.CatalogVersion}}
	for _, x := range ints {
		v, err := strconv.ParseInt(h.Get(x.h), 10, 64)
		if err != nil {
			return st, quotes.ErrBadStamp
		}
		*x.dst = v
	}
	var err error
	if st.SemanticsVersion, err = strconv.Atoi(h.Get(HeaderSemantics)); err != nil {
		return st, quotes.ErrBadStamp
	}
	if st.SearchVersion, err = strconv.Atoi(h.Get(HeaderSearch)); err != nil {
		return st, quotes.ErrBadStamp
	}
	if st.WorkBudget, err = strconv.Atoi(h.Get(HeaderWorkBudget)); err != nil {
		return st, quotes.ErrBadStamp
	}
	if st.EvaluatedAt, err = time.Parse(time.RFC3339Nano, h.Get(HeaderEvaluatedAt)); err != nil {
		return st, quotes.ErrBadStamp
	}
	return st, nil
}

func (s *Server) createQuote(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	var tDecode time.Time
	active := s.Obs.Active()
	if active {
		tDecode = time.Now()
	}
	if err := need(p, RoleCheckout); err != nil {
		writeError(w, r, err)
		return
	}
	var b QuoteBody
	if e := decodeStrict(r, body, &b, "/lines"); e != nil {
		writeError(w, r, e)
		return
	}
	if e := ValidateCart(&b); e != nil {
		writeError(w, r, e)
		return
	}
	if b.Branch != p.Branch || b.Channel != p.Channel {
		writeError(w, r, ErrForbidden)
		return
	}
	st, err := ReadStamp(r.Header, p.Scope)
	if err != nil {
		slog.Error("bad stamp from gateway", "err", err)
		writeError(w, r, err)
		return
	}
	if active {
		s.Obs.StageDecodeValidate.Observe(time.Since(tDecode))
	}
	select {
	case s.pool <- struct{}{}:
		defer func() { <-s.pool }()
	default:
		writeError(w, r, ErrBusy)
		return
	}
	req := quotes.Request{Branch: b.Branch, Channel: b.Channel, CustomerID: p.Customer, Lines: make([]catalog.SKULine, len(b.Lines))}
	for i, l := range b.Lines {
		req.Lines[i] = catalog.SKULine{SKU: l.SKU, Qty: l.Qty}
	}
	q, err := s.Quotes.Create(r.Context(), st, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, err := AppendQuote(nil, q.Row)
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusCreated
	if q.Reused {
		status = http.StatusOK
	}
	writeRaw(w, status, out)
}

func (s *Server) replay(w http.ResponseWriter, r *http.Request, p *Principal, _ []byte) {
	id := r.PathValue("id")
	if err := need(p, RoleCheckout, RoleAdmin); err != nil {
		writeError(w, r, err)
		return
	}
	if !quoteIDRe.MatchString(id) {
		writeError(w, r, postgres.ErrNotFound)
		return
	}
	if !p.Has(RoleAdmin) {
		o, err := s.DB.QuoteOwner(r.Context(), id)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if o.Scope != p.Scope {
			writeError(w, r, postgres.ErrNotFound) // another caller's quote: not revealed
			return
		}
	}
	rp, err := s.Quotes.Replay(r.Context(), id)
	if err != nil && !errors.Is(err, quotes.ErrReplayDiffer) {
		writeError(w, r, err)
		return
	}
	if !rp.Match {
		slog.Error("replay mismatch", "quote", id, "stored", rp.StoredHash, "replayed", rp.ReplayedHash)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"quote_id": id, "match": rp.Match,
		"stored":   map[string]any{"total": rp.StoredTotal, "trace_hash": rp.StoredHash},
		"replayed": map[string]any{"total": rp.ReplayedTotal, "trace_hash": rp.ReplayedHash},
	})
}

// IdempotencyKey validates the Idempotency-Key header: 1–128 printable ASCII.
func IdempotencyKey(h http.Header) (string, *APIError) {
	k := h.Get(HeaderIdempotency)
	if k == "" || len(k) > 128 {
		return "", errInvalid("", "Idempotency-Key is required (1–128 printable ASCII characters)")
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x20 || k[i] > 0x7e {
			return "", errInvalid("", "Idempotency-Key must be printable ASCII")
		}
	}
	return k, nil
}

// emptyBody accepts no body or {}.
type emptyBody struct{}

func (s *Server) redeem(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	id := r.PathValue("id")
	if err := need(p, RoleCheckout); err != nil {
		writeError(w, r, err)
		return
	}
	key, e := IdempotencyKey(r.Header)
	if e != nil {
		writeError(w, r, e)
		return
	}
	if len(body) > 0 {
		if e := decodeStrict(r, body, &emptyBody{}, ""); e != nil {
			writeError(w, r, e)
			return
		}
	}
	if !quoteIDRe.MatchString(id) {
		writeError(w, r, postgres.ErrNotFound)
		return
	}
	o, err := s.DB.QuoteOwner(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	switch {
	case o.Scope != p.Scope || o.Branch != p.Branch || o.Channel != p.Channel:
		writeError(w, r, ErrForbidden)
		return
	case o.CustomerID != p.Customer:
		writeError(w, r, ErrCustomerMismatch)
		return
	}
	res, err := s.Checkout.Redeem(r.Context(), checkout.Principal{ID: p.ID, Scope: p.Scope}, key, checkout.RedeemRequest{QuoteID: id, CustomerID: p.Customer})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeRaw(w, res.Response.Status, res.Raw) // the stored bytes: retries are identical
}

// RefundBody is POST /orders/{id}/refunds.
type RefundBody struct {
	Units []UnitRef `json:"units"`
}

// UnitRef names one unit of an order.
type UnitRef struct {
	Line int `json:"line"`
	Unit int `json:"unit"`
}

func (s *Server) refund(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	id := r.PathValue("id")
	if err := need(p, RoleCheckout, RoleRefundBr, RoleRefundAny); err != nil {
		writeError(w, r, err)
		return
	}
	key, e := IdempotencyKey(r.Header)
	if e != nil {
		writeError(w, r, e)
		return
	}
	var b RefundBody
	if e := decodeStrict(r, body, &b, ""); e != nil {
		writeError(w, r, e)
		return
	}
	if len(b.Units) == 0 || len(b.Units) > MaxUnits {
		writeError(w, r, errStatus(http.StatusBadRequest, "invalid_units", "1 to 500 units"))
		return
	}
	if !orderIDRe.MatchString(id) {
		writeError(w, r, postgres.ErrNotFound)
		return
	}
	cp := checkout.Principal{ID: p.ID, Scope: p.Scope, RefundAny: p.Has(RoleRefundAny)}
	if p.Has(RoleRefundBr) {
		cp.RefundBranch = p.Branch
	}
	units := make([][2]int, len(b.Units))
	for i, u := range b.Units {
		units[i] = [2]int{u.Line, u.Unit}
	}
	res, err := s.Checkout.Refund(r.Context(), cp, key, checkout.RefundRequest{OrderID: id, Units: units})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeRaw(w, res.Response.Status, res.Raw)
}

// PrepareBody is POST /internal/prepare (gateway → replica, publish step 2).
type PrepareBody struct {
	RuleVersion    int64 `json:"rule_version"`
	CatalogVersion int64 `json:"catalog_version"`
}

func (s *Server) prepare(w http.ResponseWriter, r *http.Request, p *Principal, body []byte) {
	if p.ID != SystemGateway {
		writeError(w, r, ErrForbidden)
		return
	}
	var b PrepareBody
	if e := decodeStrict(r, body, &b, ""); e != nil {
		writeError(w, r, e)
		return
	}
	out := map[string]string{}
	if b.RuleVersion > 0 {
		if _, err := s.Quotes.Store.Rules(r.Context(), b.RuleVersion); err != nil {
			writeError(w, r, err)
			return
		}
		_, sum, err := s.DB.RuleVersion(r.Context(), b.RuleVersion)
		if err != nil {
			writeError(w, r, err)
			return
		}
		out["rule_checksum"] = sum
	}
	if b.CatalogVersion > 0 {
		if _, err := s.Quotes.Store.Catalog(r.Context(), b.CatalogVersion); err != nil {
			writeError(w, r, err)
			return
		}
		_, sum, err := s.DB.CatalogVersion(r.Context(), b.CatalogVersion)
		if err != nil {
			writeError(w, r, err)
			return
		}
		out["catalog_checksum"] = sum
	}
	writeJSON(w, http.StatusOK, out)
}

// --- quote encoding ---

type savedLine struct {
	SKU       string `json:"sku"`
	Qty       int    `json:"qty"`
	UnitPrice int64  `json:"unit_price"`
}

type savedUnit struct {
	Line      int      `json:"line"`
	Unit      int      `json:"unit"`
	Paid      int64    `json:"paid"`
	Discounts [][2]any `json:"discounts"`
}

// AppendQuote encodes a stored quote as the POST /quotes response, from
// the row alone, so a retry returns the same bytes as the first answer.
func AppendQuote(dst []byte, q *postgres.QuoteRow) ([]byte, error) {
	var lines []savedLine
	if err := json.Unmarshal(q.Lines, &lines); err != nil {
		return nil, err
	}
	var units []savedUnit
	if err := json.Unmarshal(q.Allocations, &units); err != nil {
		return nil, err
	}
	type unitOut struct {
		Unit      int           `json:"unit"`
		Paid      int64         `json:"paid"`
		Discounts []discountOut `json:"discounts"`
	}
	type lineOut struct {
		Line      int       `json:"line"`
		SKU       string    `json:"sku"`
		Qty       int       `json:"qty"`
		UnitPrice int64     `json:"unit_price"`
		Discount  int64     `json:"discount"`
		Paid      int64     `json:"paid"`
		Units     []unitOut `json:"units"`
	}
	out := make([]lineOut, len(lines))
	for i, l := range lines {
		out[i] = lineOut{Line: i, SKU: l.SKU, Qty: l.Qty, UnitPrice: l.UnitPrice, Units: []unitOut{}}
	}
	for _, u := range units {
		if u.Line < 0 || u.Line >= len(out) {
			continue
		}
		uo := unitOut{Unit: u.Unit, Paid: u.Paid, Discounts: []discountOut{}}
		for _, d := range u.Discounts {
			id, _ := d[0].(string)
			amt, _ := d[1].(float64)
			uo.Discounts = append(uo.Discounts, discountOut{Rule: id, Amount: int64(amt)})
		}
		l := &out[u.Line]
		l.Units = append(l.Units, uo)
		l.Paid += u.Paid
		l.Discount += out[u.Line].UnitPrice - u.Paid
	}
	v := struct {
		QuoteID          string          `json:"quote_id"`
		RuleVersion      int64           `json:"rule_version"`
		CatalogVersion   int64           `json:"catalog_version"`
		SemanticsVersion int             `json:"semantics_version"`
		SearchVersion    int             `json:"search_version"`
		EvaluatedAt      time.Time       `json:"evaluated_at"`
		RedeemBy         time.Time       `json:"redeem_by"`
		Gross            int64           `json:"gross"`
		ItemDiscount     int64           `json:"item_discount"`
		OrderDiscount    int64           `json:"order_discount"`
		Total            int64           `json:"total"`
		FactsProvisional bool            `json:"facts_provisional"`
		Lines            []lineOut       `json:"lines"`
		Trace            json.RawMessage `json:"trace"`
		TraceHash        string          `json:"trace_hash"`
	}{q.QuoteID, q.RuleVersion, q.CatalogVersion, q.SemanticsVersion, q.SearchVersion, q.EvaluatedAt.UTC(), q.RedeemBy.UTC(),
		q.Gross, q.ItemDiscount, q.OrderDiscount, q.Total, q.CustomerID != "" && !q.FactsAvailable, out, q.Trace, q.TraceHash}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(dst, b...), nil
}

type discountOut struct {
	Rule   string `json:"rule"`
	Amount int64  `json:"amount"`
}
