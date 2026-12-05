package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

// memSource serves one generator rule version and the generator catalog.
type memSource struct {
	rules, cat []byte
	rsum, csum string
}

func (m memSource) RuleVersion(context.Context, int64) ([]byte, string, error) {
	return m.rules, m.rsum, nil
}
func (m memSource) CatalogVersion(context.Context, int64) ([]byte, string, error) {
	return m.cat, m.csum, nil
}
func (m memSource) ActivePointer(context.Context) (postgres.Active, error) {
	return postgres.Active{RuleVersion: 1, CatalogVersion: 1, Epoch: 1}, nil
}

// overheadCase is a real stored quote row (priced by quotes.Draft without a
// database) and the request body that produced it.
type overheadCase struct {
	name string
	body []byte
	row  *postgres.QuoteRow
}

func overheadCases(tb testing.TB) []overheadCase {
	snap, err := rules.Compile(generator.PricingVersion(generator.PricingRepresentative))
	if err != nil {
		tb.Fatal(err)
	}
	cat, err := catalog.Decode(generator.CatalogJSON("UTC"))
	if err != nil {
		tb.Fatal(err)
	}
	src := memSource{snap.Canonical(), cat.Canonical(), snap.Checksum(), cat.Checksum()}
	qs := &quotes.Service{Store: quotes.NewStore(src, 0), Deadline: 5 * time.Second}
	st := quotes.Stamp{CallerScope: "svc:till", RequestID: "r", RuleVersion: 1, CatalogVersion: 1,
		SemanticsVersion: pricing.SemanticsV1, SearchVersion: pricing.DefaultSearchVersion, WorkBudget: pricing.DefaultWorkBudget, EvaluatedAt: generator.PricingAt}
	var out []overheadCase
	for _, n := range []int{30, 100} {
		in := generator.PricingInput(generator.PricingRepresentative, 1)
		var lines []catalog.SKULine
		var body bytes.Buffer
		body.WriteString(`{"branch":"B00","channel":"app","lines":[`)
		for i := 0; i < n; i++ {
			l := in.Lines[i%len(in.Lines)]
			qty := min(l.Qty, 5)
			lines = append(lines, catalog.SKULine{SKU: l.Item.SKU, Qty: qty})
			if i > 0 {
				body.WriteByte(',')
			}
			fmt.Fprintf(&body, `{"sku":%q,"qty":%d}`, l.Item.SKU, qty)
		}
		body.WriteString(`]}`)
		d, err := qs.Draft(context.Background(), st, quotes.Request{Branch: "B00", Channel: "app", Lines: lines},
			func(time.Time) (quotes.Inputs, error) { return quotes.Inputs{}, nil })
		if err != nil {
			tb.Fatalf("%d lines: %v", n, err)
		}
		out = append(out, overheadCase{name: strconv.Itoa(n) + "_lines", body: body.Bytes(), row: d.Row})
	}
	return out
}

var stampHeaders = map[string]string{
	HeaderRequestID: "k:abc", HeaderRuleVersion: "1", HeaderCatalog: "1", HeaderSemantics: "1", HeaderSearch: "1",
	HeaderWorkBudget: "200000", HeaderEvaluatedAt: "2027-04-14T12:30:00Z",
}

var overheadP = &Principal{ID: "svc:till", Scope: "svc:till", Roles: []string{RoleCheckout}, Branch: "B00", Channel: "app"}

// apiOverhead is everything POST /quotes does on a replica except pricing
// and the database: read, verify, principal, strict decode, cart limits,
// stamp, and encoding the stored row.
func apiOverhead(tb testing.TB, c overheadCase) {
	r := httptest.NewRequest("POST", "/quotes", bytes.NewReader(c.body))
	r.Header.Set("Content-Type", "application/json")
	SetPrincipal(r.Header, overheadP)
	for k, v := range stampHeaders {
		r.Header.Set(k, v)
	}
	Sign(r, c.body, "k1", key1, now) // the gateway's cost, not the replica's; measured separately below
	w := httptest.NewRecorder()
	body, e := readBody(r, MaxBody)
	if e != nil {
		tb.Fatal(e)
	}
	if err := Verify(r, body, Keys{"k1": key1}, now); err != nil {
		tb.Fatal(err)
	}
	p, err := ReadPrincipal(r.Header)
	if err != nil {
		tb.Fatal(err)
	}
	var b QuoteBody
	if e := decodeStrict(r, body, &b, "/lines"); e != nil {
		tb.Fatal(e)
	}
	if e := ValidateCart(&b); e != nil {
		tb.Fatal(e)
	}
	if _, err := ReadStamp(r.Header, p.Scope); err != nil {
		tb.Fatal(err)
	}
	out, err := AppendQuote(nil, c.row)
	if err != nil {
		tb.Fatal(err)
	}
	writeRaw(w, 201, out)
}

func BenchmarkAPIOverhead(b *testing.B) {
	for _, c := range overheadCases(b) {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				apiOverhead(b, c)
			}
		})
	}
}

func BenchmarkSign(b *testing.B) {
	c := overheadCases(b)[0]
	r := httptest.NewRequest("POST", "/quotes", bytes.NewReader(c.body))
	SetPrincipal(r.Header, overheadP)
	for k, v := range stampHeaders {
		r.Header.Set(k, v)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Sign(r, c.body, "k1", key1, now)
	}
}

// TestAPIOverheadP95 is the acceptance check: API overhead under 2 ms p95
// (timed loop, 2,000 requests per case).
func TestAPIOverheadP95(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("latency gate: run without -race and -short")
	}
	for _, c := range overheadCases(t) {
		d := make([]time.Duration, 2000)
		for i := range d {
			s := time.Now()
			apiOverhead(t, c)
			d[i] = time.Since(s)
		}
		slices.Sort(d)
		p50, p95, p99 := d[len(d)/2], d[len(d)*95/100], d[len(d)*99/100]
		t.Logf("%s: p50 %v p95 %v p99 %v (response %d bytes)", c.name, p50, p95, p99, len(mustQuote(t, c.row)))
		if p95 > 2*time.Millisecond {
			t.Errorf("%s: p95 %v over the 2 ms budget", c.name, p95)
		}
	}
}

func mustQuote(t *testing.T, row *postgres.QuoteRow) []byte {
	b, err := AppendQuote(nil, row)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestAppendQuoteStable: the same row encodes to the same bytes.
func TestAppendQuoteStable(t *testing.T) {
	for _, c := range overheadCases(t) {
		a, b := mustQuote(t, c.row), mustQuote(t, c.row)
		if !bytes.Equal(a, b) {
			t.Fatalf("%s: unstable encoding", c.name)
		}
	}
}

// Per-stage budgets (docs/PHASES.md): decode and validate 1 ms, encode
// 0.5 ms.
func decodeValidate(tb testing.TB, body []byte) {
	r := httptest.NewRequest("POST", "/quotes", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	var b QuoteBody
	if e := decodeStrict(r, body, &b, "/lines"); e != nil {
		tb.Fatal(e)
	}
	if e := ValidateCart(&b); e != nil {
		tb.Fatal(e)
	}
}

func BenchmarkDecodeValidate(b *testing.B) {
	for _, c := range overheadCases(b) {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				decodeValidate(b, c.body)
			}
		})
	}
}

func BenchmarkEncodeQuote(b *testing.B) {
	for _, c := range overheadCases(b) {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			var buf []byte
			for i := 0; i < b.N; i++ {
				var err error
				if buf, err = AppendQuote(buf[:0], c.row); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestStageP95(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("latency gate: run without -race and -short")
	}
	for _, c := range overheadCases(t) {
		for _, st := range []struct {
			name   string
			budget time.Duration
			f      func()
		}{
			{"decode+validate", time.Millisecond, func() { decodeValidate(t, c.body) }},
			{"encode", 500 * time.Microsecond, func() { mustQuote(t, c.row) }},
		} {
			d := make([]time.Duration, 2000)
			for i := range d {
				s := time.Now()
				st.f()
				d[i] = time.Since(s)
			}
			slices.Sort(d)
			p95 := d[len(d)*95/100]
			t.Logf("%s %s: p50 %v p95 %v (budget %v)", c.name, st.name, d[len(d)/2], p95, st.budget)
			if p95 > st.budget {
				t.Errorf("%s %s: p95 %v over %v", c.name, st.name, p95, st.budget)
			}
		}
	}
}
