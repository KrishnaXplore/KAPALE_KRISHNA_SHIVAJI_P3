package quotes_test

import (
	"fmt"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/quotes"
)

// BenchmarkQuoteWrite is the durable write alone (pool acquisition, one
// INSERT … ON CONFLICT, commit) of a representative 30-line quote.
func BenchmarkQuoteWrite(b *testing.B) {
	e := newEnv(b)
	e.publish(b, rulesDoc(0), london)
	q, err := e.svc.Create(ctx, stamp(e.store.Active(), "bench", "seed", generator.PricingAt), cart(1, "cust-1"))
	if err != nil {
		b.Fatal(err)
	}
	row := *q.Row
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := row
		r.QuoteID, r.RequestID = quotes.NewQuoteID(time.Now()), fmt.Sprintf("w%d", i)
		if _, ins, _, err := e.db.InsertQuote(ctx, &r); err != nil || !ins {
			b.Fatal(err)
		}
	}
}

// BenchmarkCreate is a whole quote: priced lines, business time, pricing,
// trace, write. Carts that exceed the search budget are skipped (cycled
// from the 200 representative carts).
func BenchmarkCreate(b *testing.B) {
	e := newEnv(b)
	e.publish(b, rulesDoc(0), london)
	a := e.store.Active()
	var carts []quotes.Request
	for s := uint64(0); len(carts) < 50; s++ {
		if _, err := e.svc.Create(ctx, stamp(a, "probe", fmt.Sprint(s), generator.PricingAt), cart(s, "cust-1")); err == nil {
			carts = append(carts, cart(s, "cust-1"))
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.svc.Create(ctx, stamp(a, "bench", fmt.Sprint(i), generator.PricingAt), carts[i%len(carts)]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkColdLoad loads a historical rule version into an empty store:
// read, recompile, verify the checksum.
func BenchmarkColdLoad(b *testing.B) {
	e := newEnv(b)
	big := generator.PricingRepresentative
	big.Rules = 2000
	v2000 := e.publish(b, generator.PricingVersion(big), london).RuleVersion
	v500 := e.publish(b, rulesDoc(0), nil).RuleVersion // a subset: retires the rest
	for _, c := range []struct {
		name string
		v    int64
	}{{"rules=500", v500}, {"rules=2000", v2000}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				s := quotes.NewStore(e.db, 0)
				if _, err := s.Rules(ctx, c.v); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
