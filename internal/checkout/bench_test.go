package checkout_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
)

// genEnv publishes the generator's version (500 rules) and catalog, for
// representative 30-line carts.
func genEnv(t testing.TB, spec generator.PricingSpec) *env {
	e := newEnv(t)
	e.publish(string(generator.PricingVersion(spec)), string(generator.CatalogJSON("Europe/London")))
	return e
}

// genQuote is the first cart from seed on of spec that prices within the
// search budget (as Phase 4's benchmarks skip budget-exceeded carts), for
// customer, priced now.
func (e *env) genQuote(spec generator.PricingSpec, seed uint64, customer string) *postgres.QuoteRow {
	e.t.Helper()
	a := e.quotes.Store.Active()
	for try := 0; try < 1000; try, seed = try+1, seed+1 {
		in := generator.PricingInput(spec, seed)
		req := quotes.Request{Branch: in.Branch, Channel: in.Channel, CustomerID: customer}
		for _, l := range in.Lines {
			req.Lines = append(req.Lines, catalog.SKULine{SKU: l.Item.SKU, Qty: l.Qty})
		}
		q, err := e.quotes.Create(ctx, quotes.Stamp{CallerScope: app.Scope, RequestID: fmt.Sprintf("g-%d", e.n.Add(1)),
			RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion, SemanticsVersion: pricing.SemanticsV1,
			SearchVersion: pricing.DefaultSearchVersion, EvaluatedAt: time.Now(), WorkBudget: pricing.DefaultWorkBudget}, req)
		if err != nil && strings.Contains(err.Error(), "search_budget_exceeded") {
			continue
		}
		if err != nil {
			e.t.Fatal(err)
		}
		return q.Row
	}
	e.t.Fatal("no cart within the search budget")
	return nil
}

// Uncontended redeem on representative 30-line carts: p95 from transaction
// start through commit below 30 ms; pool wait reported separately.
func TestUncontendedLatency(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("latency measurement (not under -short or -race)")
	}
	e := genEnv(t, generator.PricingRepresentative)
	const n = 300
	qs := make([]*postgres.QuoteRow, n)
	for i := range qs {
		qs[i] = e.genQuote(generator.PricingRepresentative, uint64(i), fmt.Sprintf("lat-%d", i))
	}
	var total, pool, ins, lock, price, write []time.Duration
	for i, q := range qs {
		r := e.redeem(e.instance, app, fmt.Sprintf("lat-%d", i), q)
		if r.Response.Status != 200 {
			t.Fatalf("%d: %+v", i, r.Response)
		}
		tm := r.Timing
		total, pool, ins = append(total, tm.Total), append(pool, tm.PoolWait), append(ins, tm.CustomerInsert)
		lock = append(lock, tm.Operation+tm.CustomerLock+tm.QuoteLock+tm.RevocationWait)
		price, write = append(price, tm.Pricing), append(write, tm.Write)
	}
	t.Logf("uncontended redeem, %d representative 30-line carts:", n)
	t.Logf("  transaction start→commit %s", pct(total))
	t.Logf("  pool wait %s", pct(pool))
	t.Logf("  customer insert %s; locks (operation, customer, quote, revocation) %s", pct(ins), pct(lock))
	t.Logf("  facts read + repricing %s; writes through commit %s", pct(price), pct(write))
	if p := p95(total); p >= 30*time.Millisecond {
		t.Errorf("p95 %v ≥ 30 ms", p)
	}
}

func p95(xs []time.Duration) time.Duration {
	s := append([]time.Duration(nil), xs...)
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s[min(len(s)-1, len(s)*95/100)]
}

// BenchmarkRedeem: one redeem transaction per op, quotes prepared outside
// the timer. representative: a new customer each op (the full write path:
// reprice, order, units, claims, visit, revision, notify). limit_used, the
// adversarial path: the customer's limits are gone, so the reprice differs
// and a revised quote is stored instead. (The dense and adversarial pricing
// specs exceed the default search budget on every cart at quote time, so
// they never reach checkout.)
func BenchmarkRedeem(b *testing.B) {
	b.Run("representative", func(b *testing.B) {
		spec := generator.PricingRepresentative
		e := genEnv(b, spec)
		qs := make([]*postgres.QuoteRow, b.N)
		for i := range qs {
			qs[i] = e.genQuote(spec, uint64(i%64), fmt.Sprintf("b-%d", i))
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r, err := e.co.Redeem(ctx, app, fmt.Sprintf("b-%d", i), checkout.RedeemRequest{QuoteID: qs[i].QuoteID, CustomerID: qs[i].CustomerID})
			if err != nil || r.Response.Status != 200 {
				b.Fatalf("%v %+v", err, r)
			}
		}
	})
	b.Run("limit_used", func(b *testing.B) {
		e := newEnv(b)
		qs := make([]*postgres.QuoteRow, b.N+1)
		for i := range qs {
			qs[i] = e.quote(e.instance, "same", time.Time{}, "burger", "cola", "fries", "shake")
		}
		if r := e.redeem(e.instance, app, "first", qs[b.N]); r.Response.Status != 200 {
			b.Fatal(r.Response)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r, err := e.co.Redeem(ctx, app, fmt.Sprintf("l-%d", i), checkout.RedeemRequest{QuoteID: qs[i].QuoteID, CustomerID: "same"})
			if err != nil || r.Response.Code != "price_changed" {
				b.Fatalf("%v %+v", err, r)
			}
		}
	})
}

// BenchmarkRefund: refund every unit of a 30-line order (one transaction).
func BenchmarkRefund(b *testing.B) {
	spec := generator.PricingRepresentative
	e := genEnv(b, spec)
	orders := make([]*checkout.OrderView, b.N)
	for i := range orders {
		q := e.genQuote(spec, uint64(i%64), fmt.Sprintf("rf-%d", i))
		orders[i] = e.redeem(e.instance, app, fmt.Sprintf("rf-%d", i), q).Response.Order
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		units := make([][2]int, len(orders[i].Units))
		for j, u := range orders[i].Units {
			units[j] = [2]int{u.Line, u.Unit}
		}
		r, err := e.co.Refund(ctx, app, fmt.Sprintf("rf-%d", i), checkout.RefundRequest{OrderID: orders[i].OrderID, Units: units})
		if err != nil || r.Response.Status != 200 {
			b.Fatalf("%v %+v", err, r)
		}
	}
}
