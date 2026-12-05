package gateway_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/gateway"
	"p3/internal/httpapi"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/internal/quotes"
	"p3/migrations"
)

var ctx = context.Background()

// Catalog: burger 1000, cola 300 at B1 and B2 (London).
const catalogDoc = `{"schema_version":1,"timezone":"Europe/London","items":[
 {"sku":"burger","category":"food","brand":"x","prices":[{"branch":"B1","unit_price":1000},{"branch":"B2","unit_price":1000}]},
 {"sku":"cola","category":"drink","brand":"x","prices":[{"branch":"B1","unit_price":300},{"branch":"B2","unit_price":300}]}]}`

func rule(id, sku string, amount int) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"availability":{"branches":["B1","B2"]},`+
		`"pattern":[{"slot":"i","select":{"sku":{"in":[%q]}},"qty":1,"role":"target","pick":"any"}],`+
		`"benefit":{"type":"amount_off","slot":"i","amount":%d},"policy":{"priority":1,"stackable":true}}`, id, id, sku, amount)
}

func rulesDoc(ids ...string) string {
	var rs []string
	for _, id := range ids {
		rs = append(rs, rule(id, "burger", 100))
	}
	return `{"schema_version":1,"rules":[` + strings.Join(rs, ",") + `]}`
}

const (
	kid1 = "k1"
	kid2 = "k2"
)

var (
	hmac1 = bytes.Repeat([]byte{7}, 32)
	hmac2 = bytes.Repeat([]byte{8}, 32)
)

// replicaInst is one replica: its own pool, caches and HTTP server.
type replicaInst struct {
	db     *postgres.DB
	srv    *httptest.Server
	facts  *quotes.FactsCache
	store  *quotes.Store
	cancel context.CancelFunc
	// gate, when set, is called before the replica handles a request
	// (fault injection: kill the replica mid-request).
	gate atomic.Pointer[func(w http.ResponseWriter, r *http.Request) bool]
}

type env struct {
	t        testing.TB
	url      string
	db       *postgres.DB
	replicas []*replicaInst
	gw       *gateway.Gateway
	gwSrv    *httptest.Server
	ssoKey   ed25519.PrivateKey
	custKey  ed25519.PrivateKey
	n        atomic.Int64
	fiveHund atomic.Int64 // any 500 seen anywhere (error-mapping sweep)
}

type envOpts struct {
	replicas int
	fourEyes bool
	gwKeys   [2]string // kid the gateway signs with
	// replica key sets (default: both kids)
	keys httpapi.Keys
	// rules and catalog documents (default: rulesDoc("R1") and catalogDoc)
	rules, catalog string
	// transport to the replicas (default gateway.NewTransport)
	transport http.RoundTripper
}

func newEnv(t testing.TB, o envOpts) *env {
	t.Helper()
	if o.replicas == 0 {
		o.replicas = 2
	}
	if o.keys == nil {
		o.keys = httpapi.Keys{kid1: hmac1, kid2: hmac2}
	}
	url := pgtest.Empty(t)
	e := &env{t: t, url: url}
	db, err := postgres.Open(ctx, url, 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := postgres.Migrate(ctx, db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	e.db = db
	pub := &control.Publisher{DB: db}
	if o.rules == "" {
		o.rules, o.catalog = rulesDoc("R1"), catalogDoc
	}
	if _, err := pub.Publish(ctx, control.Request{PublishID: "seed", RequestedBy: "test", Rules: []byte(o.rules), Catalog: []byte(o.catalog)}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < o.replicas; i++ {
		e.replicas = append(e.replicas, e.newReplica(o.keys))
	}

	dir := t.TempDir()
	var pubSSO, pubCust ed25519.PublicKey
	pubSSO, e.ssoKey, _ = ed25519.GenerateKey(rand.Reader)
	pubCust, e.custKey, _ = ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(dir, "sso.json"), gateway.JWKSFor(map[string]ed25519.PublicKey{"sso1": pubSSO}), 0o644) //nolint:errcheck
	os.WriteFile(filepath.Join(dir, "cust.json"), gateway.JWKSFor(map[string]ed25519.PublicKey{"c1": pubCust}), 0o644) //nolint:errcheck

	var bases []string
	for _, r := range e.replicas {
		bases = append(bases, r.srv.URL)
	}
	gctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	e.gw = &gateway.Gateway{DB: db, Creds: &gateway.Credentials{DB: db, Poll: time.Second}, Replicas: bases, Kid: kid1, Key: hmac1,
		FourEyes: o.fourEyes, Probe: 100 * time.Millisecond, PrepareTimeout: 2 * time.Second, Transport: o.transport,
		SSO:      &gateway.Verifier{Issuer: "p3-sso", Audience: "p3", Keys: &gateway.JWKS{Source: filepath.Join(dir, "sso.json")}},
		Customer: &gateway.Verifier{Issuer: "p3-customers", Audience: "p3", Keys: &gateway.JWKS{Source: filepath.Join(dir, "cust.json")}}}
	if o.gwKeys[0] == kid2 {
		e.gw.Kid, e.gw.Key = kid2, hmac2
	}
	if err := e.gw.Creds.Start(gctx); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.Start(gctx); err != nil {
		t.Fatal(err)
	}
	e.gwSrv = httptest.NewServer(e.sweep(e.gw.Handler()))
	t.Cleanup(e.gwSrv.Close)
	t.Cleanup(func() {
		if n := e.fiveHund.Load(); n > 0 {
			t.Errorf("error-mapping sweep: %d responses with status 500", n)
		}
	})
	return e
}

// sweep counts 500s (no accidental internal errors).
func (e *env) sweep(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRec{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		if rec.status == http.StatusInternalServerError {
			e.fiveHund.Add(1)
		}
	})
}

type statusRec struct {
	http.ResponseWriter
	status int
}

func (s *statusRec) WriteHeader(c int) { s.status = c; s.ResponseWriter.WriteHeader(c) }

func (s *statusRec) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (e *env) newReplica(keys httpapi.Keys) *replicaInst {
	t := e.t
	db, err := postgres.Open(ctx, e.url, 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	store := quotes.NewStore(db, 0)
	if _, err := store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	facts := &quotes.FactsCache{DB: db, LoadTimeout: 5 * time.Second}
	if err := facts.Start(rctx); err != nil {
		t.Fatal(err)
	}
	qs := &quotes.Service{DB: db, Store: store, Facts: facts, Revocations: quotes.DBRevocations{DB: db}, Deadline: 5 * time.Second}
	var corpus []quotes.SimCart
	for i := 0; i < 20; i++ {
		in := generator.PricingInput(generator.PricingRepresentative, uint64(i+1))
		corpus = append(corpus, quotes.SimCart{Lines: in.Lines, Branch: in.Branch, Channel: in.Channel, At: in.At, Location: in.Location})
	}
	srv := &httpapi.Server{Keys: keys, DB: db, Quotes: qs, Facts: facts,
		Checkout: &checkout.Service{DB: db, Quotes: qs, Deadline: 5 * time.Second},
		Control:  &control.Service{DB: db, Quotes: qs, Corpus: corpus}}
	r := &replicaInst{db: db, facts: facts, store: store, cancel: cancel}
	h := srv.Handler()
	r.srv = httptest.NewServer(e.sweep(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if g := r.gate.Load(); g != nil && !(*g)(w, req) {
			return
		}
		h.ServeHTTP(w, req)
	})))
	t.Cleanup(r.srv.Close)
	go func() { // follow the active pointer like cmd/p3
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-tk.C:
				store.Refresh(rctx) //nolint:errcheck
			}
		}
	}()
	return r
}

// --- callers ---

// svc issues a service credential with scopes (role:…, branch:…, channel:…).
func (e *env) svc(service string, scopes ...string) *control.IssuedCredential {
	e.t.Helper()
	c, err := control.IssueCredential(ctx, e.db, service, scopes, time.Hour, "test")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.gw.Creds.Reload(ctx); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) till(service, branch string) string {
	return e.svc(service, "role:checkout.service", "branch:"+branch, "channel:app").Token
}

func (e *env) user(sub string, roles ...string) string {
	now := time.Now()
	return gateway.Mint(e.ssoKey, "sso1", gateway.Claims{Iss: "p3-sso", Sub: sub, Aud: []string{"p3"}, Exp: now.Add(time.Hour).Unix(), Roles: roles})
}

func (e *env) customer(sub string) string {
	now := time.Now()
	return gateway.Mint(e.custKey, "c1", gateway.Claims{Iss: "p3-customers", Sub: sub, Aud: []string{"p3"}, Exp: now.Add(time.Hour).Unix()})
}

type resp struct {
	status int
	body   []byte
	hdr    http.Header
}

func (r resp) json(t testing.TB) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("status %d body %q: %v", r.status, r.body, err)
	}
	return m
}

func (r resp) code() string {
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	json.Unmarshal(r.body, &e) //nolint:errcheck
	return e.Error.Code
}

type call struct {
	method, path string
	token, cust  string
	key          string
	body         any
}

func (e *env) do(c call) resp {
	e.t.Helper()
	return doURL(e.t, e.gwSrv.URL, c)
}

func doURL(t testing.TB, base string, c call) resp {
	t.Helper()
	var body io.Reader
	switch b := c.body.(type) {
	case nil:
	case string:
		body = strings.NewReader(b)
	case []byte:
		body = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		body = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(c.method, base+c.path, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.cust != "" {
		req.Header.Set("X-Customer-Token", c.cust)
	}
	if c.key != "" {
		req.Header.Set("Idempotency-Key", c.key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, b, res.Header}
}

func cart(branch string, lines ...string) map[string]any {
	var ls []map[string]any
	for _, l := range lines {
		sku, q, _ := strings.Cut(l, ":")
		n := 1
		fmt.Sscan(q, &n) //nolint:errcheck
		ls = append(ls, map[string]any{"sku": sku, "qty": n})
	}
	return map[string]any{"branch": branch, "channel": "app", "lines": ls}
}

// quote creates a quote through the gateway and returns its ID.
func (e *env) quote(token, cust, branch string, lines ...string) string {
	e.t.Helper()
	r := e.do(call{method: "POST", path: "/quotes", token: token, cust: cust, body: cart(branch, lines...)})
	if r.status != 201 {
		e.t.Fatalf("quote: %d %s", r.status, r.body)
	}
	return r.json(e.t)["quote_id"].(string)
}

func (e *env) key() string { return fmt.Sprintf("key-%d-%d", time.Now().UnixNano(), e.n.Add(1)) }

// redeem redeems a quote and returns the response.
func (e *env) redeem(token, cust, id, key string) resp {
	return e.do(call{method: "POST", path: "/quotes/" + id + "/redeem", token: token, cust: cust, key: key})
}

// order redeems a fresh quote and returns the order ID.
func (e *env) order(token, cust, branch string) string {
	e.t.Helper()
	r := e.redeem(token, cust, e.quote(token, cust, branch, "burger:2"), e.key())
	if r.status != 200 {
		e.t.Fatalf("redeem: %d %s", r.status, r.body)
	}
	return r.json(e.t)["order"].(map[string]any)["order_id"].(string)
}

var waitMu sync.Mutex

// eventually polls f until it returns true or d passes.
func eventually(t testing.TB, d time.Duration, f func() bool) time.Duration {
	t.Helper()
	waitMu.Lock()
	defer waitMu.Unlock()
	start := time.Now()
	for time.Since(start) < d {
		if f() {
			return time.Since(start)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
	return 0
}
