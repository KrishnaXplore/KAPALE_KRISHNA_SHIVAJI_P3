package pricing_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// benchCarts is the number of fixed-seed carts each benchmark cycles over.
const benchCarts = 200

// BenchmarkPrice measures the solver from candidate retrieval through winner
// selection and result building, cycling over fixed-seed carts of each
// corpus (harness/generator, pricing corpora) under every search version.
// ns/op, B/op and allocs/op average over carts, failures included. Custom
// metrics, from one timed pass over every cart: proved (carts whose winner
// was proven within the default work budget, out of benchCarts), all-pNN
// (latency over all attempts, failures included, so the tail shows the
// guard cost) and proved-pNN (latency over proven carts only).
func BenchmarkPrice(b *testing.B) {
	for _, spec := range []generator.PricingSpec{generator.PricingRepresentative, generator.PricingAdversarial} {
		snap, err := rules.Compile(generator.PricingVersion(spec))
		if err != nil {
			b.Fatal(err)
		}
		reqs := make([]pricing.Request, benchCarts)
		for i := range reqs {
			reqs[i] = pricing.Request{Rules: snap, Input: generator.PricingInput(spec, uint64(i))}
		}
		for _, v := range []int{pricing.SearchV1PerUnit, pricing.SearchV2UnitClass, pricing.SearchV3Decompose} {
			opt := pricing.Options{SearchVersion: v}
			b.Run(fmt.Sprintf("%s/v%d", spec.Name, v), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					pricing.Price(reqs[i%benchCarts], opt)
				}
				b.StopTimer()
				if b.N == 1 {
					return
				}
				all := make([]time.Duration, 0, benchCarts)
				var ok []time.Duration
				for _, req := range reqs {
					start := time.Now()
					_, err := pricing.Price(req, opt)
					el := time.Since(start)
					all = append(all, el)
					if err == nil {
						ok = append(ok, el)
					}
				}
				report := func(d []time.Duration, prefix string) {
					if len(d) == 0 {
						return
					}
					slices.Sort(d)
					at := func(q float64) float64 { return float64(d[int(q*float64(len(d)-1))].Nanoseconds()) }
					b.ReportMetric(at(0.50), prefix+"-p50-ns")
					b.ReportMetric(at(0.95), prefix+"-p95-ns")
					b.ReportMetric(at(0.99), prefix+"-p99-ns")
				}
				report(all, "all")
				report(ok, "proved")
				b.ReportMetric(float64(len(ok)), "proved")
				b.ReportMetric(benchCarts, "carts")
			})
		}
	}
}
