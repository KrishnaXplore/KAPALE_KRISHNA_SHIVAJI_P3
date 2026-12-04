package pricing

import (
	"slices"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/rules"
)

// settle is the Phase 3 work on a proven winner: allocation and result
// building, then the canonical trace and its hash.
func settle(s *search, opt Options, m TraceMeta) (*Result, string) {
	res, err := s.result(opt)
	if err != nil {
		panic(err)
	}
	h, err := res.TraceHash(m)
	if err != nil {
		panic(err)
	}
	return res, h
}

// highUnits is the high-unit, high-rejection fixture: 100 lines of up to 5
// units each and 2,000 rules, so most retrieved rules are rejected.
var highUnits = generator.PricingSpec{Name: "high-units", Rules: 2000, Lines: 100, Matches: 1, Orders: 2, MaxQty: 5, Seed: 11}

// BenchmarkSettle measures allocation + trace + serialization + hash alone
// (Phase 3 budget: p99 < 1 ms for a 30-line cart), with the search done
// beforehand and outside the timer. It cycles over the proven carts among
// 200 fixed-seed carts of each fixture. Custom metrics, from one timed pass
// per cart: p50/p95/p99 ns, samples (proven carts), and per-cart means of
// units, unit-rule discount records and trace entries (applied + units +
// rejected).
func BenchmarkSettle(b *testing.B) {
	for _, spec := range []generator.PricingSpec{generator.PricingRepresentative, highUnits, generator.PricingAdversarial} {
		snap, err := rules.Compile(generator.PricingVersion(spec))
		if err != nil {
			b.Fatal(err)
		}
		opt := Options{}
		var ss []*search
		for seed := uint64(0); seed < 200; seed++ {
			s, err := prepare(Request{Rules: snap, Input: generator.PricingInput(spec, seed)}, opt)
			if err != nil {
				continue
			}
			if !s.decompose() {
				s.tune()
				if s.m.err == nil {
					s.nsLevel(0)
				}
			}
			if s.m.err == nil {
				ss = append(ss, s)
			}
		}
		b.Run(spec.Name, func(b *testing.B) {
			if len(ss) == 0 {
				b.Skip("no proven cart") // adversarial: none within the budget
			}
			meta := TraceMeta{RuleVersion: 1, CatalogVersion: 1, SemanticsVersion: SemanticsV1}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				settle(ss[i%len(ss)], opt, meta)
			}
			b.StopTimer()
			if b.N == 1 {
				return
			}
			lat := make([]time.Duration, 0, len(ss))
			var units, records, entries int
			for _, s := range ss {
				start := time.Now()
				res, _ := settle(s, opt, meta)
				lat = append(lat, time.Since(start))
				units += len(res.Units)
				entries += len(res.Applied) + len(res.Units) + len(res.Rejected)
				for _, u := range res.Units {
					records += len(u.Discounts)
				}
			}
			slices.Sort(lat)
			at := func(q float64) float64 { return float64(lat[int(q*float64(len(lat)-1))].Nanoseconds()) }
			n := float64(len(ss))
			b.ReportMetric(at(0.50), "p50-ns")
			b.ReportMetric(at(0.95), "p95-ns")
			b.ReportMetric(at(0.99), "p99-ns")
			b.ReportMetric(n, "samples")
			b.ReportMetric(float64(units)/n, "units")
			b.ReportMetric(float64(records)/n, "discount-records")
			b.ReportMetric(float64(entries)/n, "trace-entries")
		})
	}
}
