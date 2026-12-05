package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/observability"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

var (
	key1 = bytes.Repeat([]byte{1}, 32)
	key2 = bytes.Repeat([]byte{2}, 32)
	now  = time.Unix(1_800_000_000, 0)
)

// signedServer has no services: every request in these tests is refused
// before a service is called.
func signedServer(keys Keys) http.Handler {
	s := &Server{Keys: keys, Now: func() time.Time { return now }}
	return s.Handler()
}

func newReq(method, path string, body []byte, p *Principal) *http.Request {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if p != nil {
		SetPrincipal(r.Header, p)
	}
	return r
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return e.Error.Code
}

var checkoutP = &Principal{ID: "svc:till", Scope: "svc:till", Roles: []string{RoleCheckout}, Branch: "B1", Channel: "app"}

func TestSignature(t *testing.T) {
	h := signedServer(Keys{"k1": key1, "k2": key2})
	body := []byte(`{"branch":"B1","channel":"app","lines":[]}`) // invalid cart: a 400 proves the signature passed
	cases := []struct {
		name string
		mut  func(r *http.Request)
		want int
	}{
		{"valid k1", func(r *http.Request) { Sign(r, body, "k1", key1, now) }, 400},
		{"valid k2 (rotation)", func(r *http.Request) { Sign(r, body, "k2", key2, now) }, 400},
		{"missing", func(r *http.Request) {}, 401},
		{"unknown kid", func(r *http.Request) { Sign(r, body, "k3", key1, now) }, 401},
		{"wrong key", func(r *http.Request) { Sign(r, body, "k1", key2, now) }, 401},
		{"skew past", func(r *http.Request) { Sign(r, body, "k1", key1, now.Add(-31*time.Second)) }, 401},
		{"skew future", func(r *http.Request) { Sign(r, body, "k1", key1, now.Add(31*time.Second)) }, 401},
		{"skew within", func(r *http.Request) { Sign(r, body, "k1", key1, now.Add(-29*time.Second)) }, 400},
		{"header changed", func(r *http.Request) {
			Sign(r, body, "k1", key1, now)
			SetPrincipal(r.Header, &Principal{ID: "svc:other", Scope: "svc:other", Roles: []string{RoleCheckout}, Branch: "B1", Channel: "app"})
		}, 401},
		{"header added", func(r *http.Request) { Sign(r, body, "k1", key1, now); r.Header.Set(HeaderRuleVersion, "9") }, 401},
		{"path changed", func(r *http.Request) { Sign(r, body, "k1", key1, now); r.URL.RawQuery = "x=1" }, 401},
		{"bad sig hex", func(r *http.Request) { r.Header.Set(HeaderSignature, "kid=k1,ts=1800000000,sig=zz") }, 401},
		{"malformed", func(r *http.Request) { r.Header.Set(HeaderSignature, "garbage") }, 401},
		{"duplicate header", func(r *http.Request) {
			Sign(r, body, "k1", key1, now)
			r.Header.Add(HeaderSignature, r.Header.Get(HeaderSignature))
		}, 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newReq("POST", "/quotes", body, checkoutP)
			c.mut(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatalf("status %d, want %d: %s", w.Code, c.want, w.Body)
			}
			if c.want == 401 && errCode(t, w) != "bad_signature" {
				t.Fatalf("code %s", errCode(t, w))
			}
		})
	}
	t.Run("body changed", func(t *testing.T) {
		r := newReq("POST", "/quotes", []byte(`{"branch":"B2","channel":"app","lines":[]}`), checkoutP)
		Sign(r, body, "k1", key1, now)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("status %d", w.Code)
		}
	})
	t.Run("no principal", func(t *testing.T) {
		r := newReq("POST", "/quotes", body, nil)
		Sign(r, body, "k1", key1, now)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("status %d", w.Code)
		}
	})
}

// do sends a correctly signed request as p.
func do(h http.Handler, method, path string, body []byte, p *Principal, hdr map[string]string) *httptest.ResponseRecorder {
	r := newReq(method, path, body, p)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	Sign(r, body, "k1", key1, now)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestValidation(t *testing.T) {
	h := signedServer(Keys{"k1": key1})
	big := `{"branch":"B1","channel":"app","lines":[{"sku":"` + strings.Repeat("x", MaxBody) + `","qty":1}]}`
	lines := func(n, qty int) string {
		var b []string
		for i := 0; i < n; i++ {
			b = append(b, fmt.Sprintf(`{"sku":"s%d","qty":%d}`, i, qty))
		}
		return `{"branch":"B1","channel":"app","lines":[` + strings.Join(b, ",") + `]}`
	}
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"oversized", big, 413, "payload_too_large"},
		{"unknown field", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1,"colour":"red"}]}`, 400, "invalid_request"},
		{"customer_id in body", `{"branch":"B1","channel":"app","customer_id":"c1","lines":[{"sku":"a","qty":1}]}`, 400, "invalid_request"},
		{"duplicate key", `{"branch":"B1","branch":"B2","channel":"app","lines":[{"sku":"a","qty":1}]}`, 400, "invalid_request"},
		{"trailing data", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1}]} {}`, 400, "invalid_request"},
		{"price", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1,"price":1}]}`, 400, "price_not_accepted"},
		{"unit_price beats unknown field", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1,"zzz":1,"unit_price":1}]}`, 400, "price_not_accepted"},
		{"amount", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1,"amount":1}]}`, 400, "price_not_accepted"},
		{"fractional qty", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1.5}]}`, 400, "invalid_request"},
		{"zero qty", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":0}]}`, 400, "invalid_request"},
		{"string qty", `{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":"1"}]}`, 400, "invalid_request"},
		{"101 lines", lines(101, 1), 400, "cart_too_large"},
		{"qty 100", lines(1, 100), 400, "cart_too_large"},
		{"501 units", lines(6, 99)[:0] + lines(51, 10), 400, "cart_too_large"},
		{"not json", `hello`, 400, "invalid_request"},
		{"deep", strings.Repeat("[", 40) + strings.Repeat("]", 40), 400, "invalid_request"},
		{"branch binding", `{"branch":"B2","channel":"app","lines":[{"sku":"a","qty":1}]}`, 403, "forbidden"},
		{"channel binding", `{"branch":"B1","channel":"web","lines":[{"sku":"a","qty":1}]}`, 403, "forbidden"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := do(h, "POST", "/quotes", []byte(c.body), checkoutP, nil)
			if w.Code != c.status || errCode(t, w) != c.code {
				t.Fatalf("got %d %s, want %d %s: %s", w.Code, errCode(t, w), c.status, c.code, w.Body)
			}
		})
	}
	t.Run("content type", func(t *testing.T) {
		body := []byte(`{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1}]}`)
		w := do(h, "POST", "/quotes", body, checkoutP, map[string]string{"Content-Type": "text/plain"})
		if w.Code != 400 && w.Code != 415 {
			t.Fatalf("status %d", w.Code)
		}
	})
	t.Run("ids and keys", func(t *testing.T) {
		for _, c := range []struct {
			path, key string
			status    int
		}{
			{"/quotes/not-an-id/redeem", "k", 404},
			{"/quotes/q_01ARZ3NDEKTSV4RRFFQ69G5FAV/redeem", "", 400},
			{"/quotes/q_01ARZ3NDEKTSV4RRFFQ69G5FAV/redeem", strings.Repeat("k", 129), 400},
			{"/quotes/q_01ARZ3NDEKTSV4RRFFQ69G5FAV/redeem", "bad\x01key", 400},
		} {
			hdr := map[string]string{}
			if c.key != "" {
				hdr[HeaderIdempotency] = c.key
			}
			if w := do(h, "POST", c.path, nil, checkoutP, hdr); w.Code != c.status {
				t.Errorf("%s key %q: %d, want %d", c.path, c.key, w.Code, c.status)
			}
		}
		refund := []byte(`{"units":[{"line":0,"unit":0}]}`)
		if w := do(h, "POST", "/orders/bad/refunds", refund, checkoutP, map[string]string{HeaderIdempotency: "k"}); w.Code != 404 {
			t.Errorf("bad order id: %d", w.Code)
		}
		if w := do(h, "POST", "/orders/o_01ARZ3NDEKTSV4RRFFQ69G5FAV/refunds", []byte(`{"units":[]}`), checkoutP, map[string]string{HeaderIdempotency: "k"}); w.Code != 400 || errCode(t, w) != "invalid_units" {
			t.Errorf("empty units: %d %s", w.Code, w.Body)
		}
	})
	t.Run("roles on replica", func(t *testing.T) {
		editor := &Principal{ID: "user:e", Scope: "user:e", Roles: []string{RoleEditor}}
		body := []byte(`{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1}]}`)
		if w := do(h, "POST", "/quotes", body, editor, nil); w.Code != 403 {
			t.Errorf("editor quote: %d", w.Code)
		}
		if w := do(h, "POST", "/internal/prepare", []byte(`{}`), checkoutP, nil); w.Code != 403 {
			t.Errorf("prepare as service: %d", w.Code)
		}
		if w := do(h, "GET", "/control/audit", nil, editor, nil); w.Code != 403 {
			t.Errorf("audit as editor: %d", w.Code)
		}
	})
}

// TestErrorMapping: every exported Err* of the service packages is either
// mapped or listed here as an internal invariant (served as 500 internal).
func TestErrorMapping(t *testing.T) {
	mapped := map[string]error{
		"catalog.ErrInvalidLines": catalog.ErrInvalidLines, "catalog.ErrNoPrice": catalog.ErrNoPrice, "catalog.ErrUnknownSKU": catalog.ErrUnknownSKU,
		"checkout.ErrForbidden": checkout.ErrForbidden, "checkout.ErrInvalidUnits": checkout.ErrInvalidUnits, "checkout.ErrKeyReused": checkout.ErrKeyReused,
		"checkout.ErrNotFound": checkout.ErrNotFound, "checkout.ErrRetryLater": checkout.ErrRetryLater,
		"control.ErrDraftKind": control.ErrDraftKind, "control.ErrEmpty": control.ErrEmpty, "control.ErrFourEyes": control.ErrFourEyes,
		"control.ErrIdempotency": control.ErrIdempotency, "control.ErrNoSimulation": control.ErrNoSimulation,
		"control.ErrSimulationBusy": control.ErrSimulationBusy, "control.ErrStale": control.ErrStale,
		"postgres.ErrIncompletePair": postgres.ErrIncompletePair, "postgres.ErrNoActive": postgres.ErrNoActive, "postgres.ErrNotFound": postgres.ErrNotFound,
		"postgres.ErrOperationReused": postgres.ErrOperationReused, "postgres.ErrRetryLater": postgres.ErrRetryLater,
		"postgres.ErrStaleEpoch": postgres.ErrStaleEpoch, "postgres.ErrFingerprint": postgres.ErrFingerprint,
		"pricing.ErrCartTooLarge": pricing.ErrCartTooLarge, "pricing.ErrInvalidInput": pricing.ErrInvalidInput,
		"pricing.ErrSearchBudget": pricing.ErrSearchBudget, "pricing.ErrSemanticsVersion": pricing.ErrSemanticsVersion,
		"quotes.ErrBadStamp": quotes.ErrBadStamp, "quotes.ErrIdempotency": quotes.ErrIdempotency, "quotes.ErrReservedScope": quotes.ErrReservedScope,
		"quotes.ErrUnsupported": quotes.ErrUnsupported, "quotes.ErrVersionUnavailable": quotes.ErrVersionUnavailable,
	}
	internal := map[string]string{
		"postgres.ErrMigrationChanged": "startup only",
		"pricing.ErrDuplicateUnit":     "allocation invariant",
		"pricing.ErrUnknownUnit":       "allocation invariant",
		"pricing.ErrFrontier":          "search invariant",
		"pricing.ErrMoney":             "int64 overflow invariant",
		"quotes.ErrReplayDiffer":       "handled by the replay handler (200 match:false)",
		"rules.ErrBadContext":          "evaluation invariant",
	}
	for name, err := range mapped {
		for _, wrapped := range []error{err, fmt.Errorf("ctx: %w", err)} {
			e, ok := Map(wrapped)
			if !ok || e.Status >= 500 && e.Code == "internal" {
				t.Errorf("%s: unmapped", name)
			}
			if strings.Contains(e.Message, "postgres:") || strings.Contains(e.Message, "ctx:") {
				t.Errorf("%s: message leaks internals: %q", name, e.Message)
			}
		}
	}
	// Every exported Err* declared in the packages must be in one of the lists.
	for _, pkg := range []string{"catalog", "checkout", "control", "postgres", "pricing", "quotes", "rules"} {
		files, _ := filepath.Glob(filepath.Join("..", pkg, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range af.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.VAR {
					continue
				}
				for _, s := range g.Specs {
					for _, n := range s.(*ast.ValueSpec).Names {
						if !strings.HasPrefix(n.Name, "Err") || !n.IsExported() {
							continue
						}
						name := pkg + "." + n.Name
						if _, ok := mapped[name]; !ok && internal[name] == "" {
							t.Errorf("%s has no HTTP mapping (add it to errorTable or to the internal list)", name)
						}
					}
				}
			}
		}
	}
	// Structured errors.
	for _, err := range []error{&rules.ValidationError{}, &catalog.ValidationError{}, &rules.ParseError{}, &postgres.HistoryError{}} {
		if e, ok := Map(err); !ok || e.Status != 422 {
			t.Errorf("%T: %v %v", err, e, ok)
		}
	}
	if _, ok := Map(errors.New("boom")); ok {
		t.Error("an unknown error must be reported as unmapped")
	}
}

// --- fuzz targets: no 500 and no panic ---

func fuzzServe(t *testing.T, method, path string, body []byte, p *Principal, hdr map[string]string) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()
	w := do(fuzzHandler, method, path, body, p, hdr)
	if w.Code >= 500 {
		t.Fatalf("%s %s → %d: %s", method, path, w.Code, w.Body)
	}
}

// fuzzHandler has no services: valid inputs that would reach a service
// are filtered out by the targets (validated by the decoders alone).
var fuzzHandler = signedServer(Keys{"k1": key1})

func FuzzQuoteRequest(f *testing.F) {
	for _, s := range []string{`{"branch":"B1","channel":"app","lines":[{"sku":"a","qty":1}]}`, `{}`, `[]`, `{"lines":[{"price":1}]}`, `{"branch":"B1","branch":"B1"}`, `{"a":{"b":{"c":[1,2,{"d":null}]}}}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var b QuoteBody
		if decodeStrict(newReq("POST", "/quotes", body, nil), body, &b, "/lines") == nil && ValidateCart(&b) == nil && b.Branch == "B1" && b.Channel == "app" {
			return // a valid cart would be priced: covered by the integration tests
		}
		fuzzServe(t, "POST", "/quotes", body, checkoutP, nil)
	})
}

func FuzzRefundRequest(f *testing.F) {
	for _, s := range []string{`{"units":[{"line":0,"unit":0}]}`, `{"units":[]}`, `{"units":[{"line":-1}]}`, `{"units":null}`, `{"units":[{"line":1e400}]}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var b RefundBody
		if decodeStrict(newReq("POST", "/", body, nil), body, &b, "") == nil && len(b.Units) > 0 && len(b.Units) <= MaxUnits {
			return
		}
		fuzzServe(t, "POST", "/orders/o_01ARZ3NDEKTSV4RRFFQ69G5FAV/refunds", body, checkoutP, map[string]string{HeaderIdempotency: "k"})
	})
}

func FuzzControlDraft(f *testing.F) {
	for _, s := range []string{`{"kind":"rules","document":{"schema_version":1,"rules":[]}}`, `{"kind":"catalog","document":{}}`, `{"kind":"x","document":1}`, `{"document":"x"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		// The document compilers run on any body that decodes: they must
		// return typed errors, never panic.
		var b DraftBody
		if decodeStrict(newReq("POST", "/", body, nil), body, &b, "") == nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("compile panic: %v", r)
					}
				}()
				if _, err := rules.Compile(b.Document); err != nil {
					if e, ok := Map(err); !ok || e.Status >= 500 {
						t.Fatalf("rules error unmapped: %v", err)
					}
				}
				if _, err := catalog.Decode(b.Document); err != nil {
					if e, ok := Map(err); !ok || e.Status >= 500 {
						t.Fatalf("catalog error unmapped: %v", err)
					}
				}
			}()
			return // a valid draft would be stored: covered by the integration tests
		}
		fuzzServe(t, "POST", "/control/drafts", body, &Principal{ID: "user:e", Scope: "user:e", Roles: []string{RoleEditor}}, nil)
	})
}

func FuzzGatewayHeaders(f *testing.F) {
	f.Add(`{"id":"svc:a","scope":"svc:a","roles":["checkout.service"]}`, "kid=k1,ts=1800000000,sig=00", "7", "2027-04-14T12:30:00Z")
	f.Add(`{"id":"","scope":""}`, "", "x", "")
	f.Fuzz(func(t *testing.T, principal, sig, version, at string) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic: %v", r)
			}
		}()
		h := http.Header{}
		h.Set(HeaderPrincipal, principal)
		h.Set(HeaderSignature, sig)
		for _, k := range []string{HeaderRuleVersion, HeaderCatalog, HeaderSemantics, HeaderSearch, HeaderWorkBudget} {
			h.Set(k, version)
		}
		h.Set(HeaderEvaluatedAt, at)
		h.Set(HeaderRequestID, version)
		if p, err := ReadPrincipal(h); err == nil {
			ReadStamp(h, p.Scope) //nolint:errcheck
		}
		r := httptest.NewRequest("POST", "/quotes", strings.NewReader(`{}`))
		r.Header = h.Clone()
		if err := Verify(r, []byte(`{}`), Keys{"k1": key1}, now); err == nil {
			t.Fatal("a forged signature verified")
		}
		w := httptest.NewRecorder()
		fuzzHandler.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("unsigned request got %d", w.Code)
		}
	})
}

// TestRoutesSorted guards Routes for the OpenAPI test.
func TestRoutesUnique(t *testing.T) {
	rs := (&Server{}).Routes()
	seen := map[string]bool{}
	for _, r := range rs {
		if seen[r] {
			t.Fatalf("duplicate route %s", r)
		}
		seen[r] = true
	}
	sort.Strings(rs)
}

func TestObservabilityAndDraining(t *testing.T) {
	reg := observability.NewRegistry(true)
	var draining atomic.Bool
	s := &Server{Keys: Keys{"k1": key1}, Now: func() time.Time { return now }, Obs: reg, Draining: &draining}
	h := s.Handler()

	// Draining makes /readyz return 503 not_ready at once.
	draining.Store(true)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "not_ready" {
		t.Fatalf("draining /readyz: %d %s", rec.Code, rec.Body.String())
	}

	// Unsigned request records signature failure, HTTPResponses, and StageEndToEnd.
	r := newReq("POST", "/quotes", []byte(`{}`), checkoutP)
	r.Header.Set(observability.TraceparentHeader, observability.NewTraceparent())
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, r)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec2.Code)
	}

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`p3_signature_failures_total{reason="missing"} 1`,
		`p3_http_responses_total{route="POST /quotes",status="401",code="bad_signature"} 1`,
		`p3_stage_end_to_end_seconds_count 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, out)
		}
	}
}
