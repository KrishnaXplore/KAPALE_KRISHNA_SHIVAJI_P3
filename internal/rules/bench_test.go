package rules_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/rules"
)

// Fixtures come from harness/generator, shared with the pricing benchmarks
// and the solver comparison.

var noon = time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC)

func evalCtx(t testing.TB, in rules.EvalInput) *rules.EvalContext {
	t.Helper()
	c, err := rules.NewEvalContext(in)
	if err != nil {
		t.Fatal(err)
	}
	return &c
}

var (
	fixtureOnce sync.Map // name -> *rules.Snapshot
)

func snapshotFor(tb testing.TB, name string, spec generator.VersionSpec) *rules.Snapshot {
	if s, ok := fixtureOnce.Load(name); ok {
		return s.(*rules.Snapshot)
	}
	s, err := rules.Compile(generator.Version(spec))
	if err != nil {
		tb.Fatal(err)
	}
	fixtureOnce.Store(name, s)
	return s
}

// ---- percentiles -------------------------------------------------------------

// percentiles runs op `samples` times after the timed loop and reports p50,
// p95 and p99 in ns from per-operation measurements. It samples afresh in
// every reported run, so with -count N each run is an independent
// measurement and benchstat sees the real variance. Go's 1-iteration probe
// round (b.N == 1) is never reported, so it is skipped to save time.
func percentiles(b *testing.B, samples int, op func()) {
	b.StopTimer()
	if b.N == 1 {
		return
	}
	d := make([]time.Duration, samples)
	for i := range d {
		start := time.Now()
		op()
		d[i] = time.Since(start)
	}
	slices.Sort(d)
	at := func(q float64) float64 { return float64(d[int(q*float64(len(d)-1))].Nanoseconds()) }
	b.ReportMetric(at(0.50), "p50-ns")
	b.ReportMetric(at(0.95), "p95-ns")
	b.ReportMetric(at(0.99), "p99-ns")
	b.ReportMetric(float64(samples), "samples")
}

// ---- benchmarks ----------------------------------------------------------------

// Full preparation: size check, decode, validate, normalise, canonicalise,
// hash, compile plans, index.
func BenchmarkPrepare(b *testing.B) {
	for _, tc := range []struct {
		name string
		spec generator.VersionSpec
	}{{"500-representative", generator.Representative}, {"2000-fallback100", generator.Fallback100}, {"2000-cartwide-heavy", generator.CartWideHeavy}} {
		doc := generator.Version(tc.spec)
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := rules.Compile(doc); err != nil {
					b.Fatal(err)
				}
			}
			percentiles(b, 300, func() { _, _ = rules.Compile(doc) })
		})
	}
}

// Candidate lookup for a 30-line cart, scratch reused (one per goroutine).
func BenchmarkCandidates(b *testing.B) {
	for _, tc := range []struct {
		name string
		spec generator.VersionSpec
	}{{"500-representative", generator.Representative}, {"2000-fallback100", generator.Fallback100}, {"2000-cartwide-heavy", generator.CartWideHeavy}} {
		s := snapshotFor(b, tc.name, tc.spec)
		carts := make([][]rules.Line, 64)
		for i := range carts {
			carts[i] = generator.Cart(30, uint64(i))
		}
		b.Run(tc.name, func(b *testing.B) {
			sc := s.NewScratch()
			total := 0
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				total += len(s.Candidates(carts[i%len(carts)], sc))
			}
			b.ReportMetric(float64(total)/float64(b.N), "candidates/op")
			b.ReportMetric(float64(s.FallbackRules()), "fallback-rules")
			b.ReportMetric(float64(s.CartWideRules()), "cartwide-rules")
			n := 0
			percentiles(b, 20000, func() { s.Candidates(carts[n%len(carts)], sc); n++ })
		})
	}
}

// Stage 1 over every candidate of a 30-line cart with a prepared context.
func BenchmarkEligible(b *testing.B) {
	s := snapshotFor(b, "500-representative", generator.Representative)
	cart := generator.Cart(30, 7)
	ctx, err := rules.NewEvalContext(rules.EvalInput{
		At: time.Date(2027, 4, 14, 12, 30, 0, 0, time.UTC), Location: time.UTC, Branch: "B03", Channel: "app", Lines: cart,
		Facts: &rules.CustomerFacts{VisitsThisMonth: 2, Redemptions: map[string][]time.Time{"R0009": {time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)}}},
	})
	if err != nil {
		b.Fatal(err)
	}
	cands := slices.Clone(s.Candidates(cart, nil))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, r := range cands {
			s.Eligible(r, &ctx)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(cands)), "ns/rule")
	b.ReportMetric(float64(len(cands)), "rules/op")
}

// Build the context once per request: timezone resolution and cart totals.
func BenchmarkNewEvalContext(b *testing.B) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		b.Skip(err)
	}
	in := rules.EvalInput{At: noon, Location: loc, Lines: generator.Cart(30, 9), Facts: &rules.CustomerFacts{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := rules.NewEvalContext(in); err != nil {
			b.Fatal(err)
		}
	}
}

// ---- enforced allocation targets ---------------------------------------------------

func TestLookupAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec generator.VersionSpec
	}{{"500-representative", generator.Representative}, {"2000-fallback100", generator.Fallback100}, {"2000-cartwide-heavy", generator.CartWideHeavy}} {
		s := snapshotFor(t, tc.name, tc.spec)
		cart := generator.Cart(30, 11)
		sc := s.NewScratch()
		if a := testing.AllocsPerRun(200, func() { s.Candidates(cart, sc) }); a > 2 {
			t.Errorf("%s: %.1f allocs per lookup, limit 2", tc.name, a)
		}
	}
}

func TestEligibleZeroAllocations(t *testing.T) {
	s := snapshotFor(t, "500-representative", generator.Representative)
	cart := generator.Cart(30, 7)
	ctx := evalCtx(t, rules.EvalInput{At: noon, Location: time.UTC, Branch: "B03", Channel: "app", Lines: cart,
		Facts: &rules.CustomerFacts{VisitsThisMonth: 2, Redemptions: map[string][]time.Time{"R0009": {noon.Add(-time.Hour)}}}})
	n := s.Len()
	if a := testing.AllocsPerRun(50, func() {
		for i := 0; i < n; i++ {
			s.Eligible(i, ctx)
		}
	}); a != 0 {
		t.Fatalf("%.2f allocs per pass over %d rules, want 0", a, n)
	}
}

// The generated fixtures have the composition the benchmarks claim.
func TestBenchFixtureComposition(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec generator.VersionSpec
	}{{"500-representative", generator.Representative}, {"2000-fallback100", generator.Fallback100}, {"2000-cartwide-heavy", generator.CartWideHeavy}} {
		s := snapshotFor(t, tc.name, tc.spec)
		if s.Len() != tc.spec.Rules || s.FallbackRules() != tc.spec.Fallback || s.CartWideRules() != tc.spec.CartWide {
			t.Errorf("%s: rules %d fallback %d cart-wide %d", tc.name, s.Len(), s.FallbackRules(), s.CartWideRules())
		}
		if len(generator.Version(tc.spec)) > rules.MaxPayloadBytes {
			t.Errorf("%s exceeds the payload limit", tc.name)
		}
	}
}
