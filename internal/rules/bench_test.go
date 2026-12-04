package rules

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- deterministic fixtures ------------------------------------------------------
//
// A menu-like catalog: 40 categories × 10 SKUs, 10 brands, 12 tags, sizes on
// drink categories. Rule versions mix every keyed selector shape plus a set
// number of fallback rules (unkeyed selectors) and cart-wide rules (empty
// pattern). Carts touch 6 categories, as a restaurant order does.

const (
	nCats    = 40
	skusEach = 10
)

var benchTags = []string{"vegan", "spicy", "kids", "hot", "cold", "new", "seasonal", "gluten-free", "halal", "organic", "combo", "promo"}

func catName(c int) string      { return fmt.Sprintf("c%02d", c) }
func skuName(c, s int) string   { return fmt.Sprintf("c%02d-s%d", c, s) }
func isDrinks(c int) bool       { return c%8 == 0 }
func benchPrice(c, s int) int64 { return int64(100 + (c*37+s*91)%4900) }

func catalogItem(c, s int) Item {
	it := Item{SKU: skuName(c, s), Category: catName(c), Brand: fmt.Sprintf("b%d", (c*7+s)%10), UnitPrice: benchPrice(c, s)}
	it.Tags = []string{benchTags[(c+s)%12]}
	if (c*s)%3 == 0 {
		it.Tags = append(it.Tags, benchTags[(c*5+s)%12])
	}
	if isDrinks(c) {
		it.Attrs = []Attr{{"size", []string{"S", "M", "L"}[s%3]}}
	}
	return it
}

type versionSpec struct {
	rules, fallback, cartWide int
	seed                      uint64
}

func genVersion(spec versionSpec) []byte {
	rng := rand.New(rand.NewPCG(spec.seed, 1))
	cat := func() int { return rng.IntN(nCats) }
	keyed := spec.rules - spec.fallback - spec.cartWide
	rules := make([]string, 0, spec.rules)
	slot := func(name, sel, role string, qty int, pick string) string {
		return fmt.Sprintf(`{"slot":%q,"select":%s,"qty":%d,"role":%q,"pick":%q}`, name, sel, qty, role, pick)
	}
	catSel := func(c int) string { return fmt.Sprintf(`{"category":{"in":[%q]}}`, catName(c)) }
	add := func(i int, pattern []string, benefit, extra string) {
		r := fmt.Sprintf(`{"id":"R%04d","name":"rule %d","pattern":[%s],"benefit":%s,"policy":{"priority":%d%s`,
			i, i, strings.Join(pattern, ","), benefit, rng.IntN(21)-10, extra)
		rules = append(rules, r)
	}
	pct := func(slot string) string {
		return fmt.Sprintf(`{"type":"percent_off","slot":%q,"basis_points":%d}`, slot, 500+rng.IntN(20)*250)
	}
	for i := 0; i < keyed; i++ {
		c := cat()
		switch i % 10 {
		case 0:
			add(i, []string{slot("item", catSel(c), "target", 1, "any")}, pct("item"), "}")
		case 1:
			s := rng.IntN(skusEach)
			sel := fmt.Sprintf(`{"sku":{"in":[%q,%q,%q]}}`, skuName(c, s), skuName(c, (s+1)%skusEach), skuName(c, (s+2)%skusEach))
			add(i, []string{slot("item", sel, "target", 1, "any")}, fmt.Sprintf(`{"type":"amount_off","slot":"item","amount":%d}`, 50+rng.IntN(200)), "}")
		case 2:
			add(i, []string{slot("buy", catSel(c), "qualifier", 2, "any"), slot("get", catSel(c), "target", 1, "cheapest")},
				`{"type":"percent_off","slot":"get","basis_points":10000}`, `,"exclusivity_group":"bxgy"}`)
		case 3:
			c2, c3 := cat(), cat()
			add(i, []string{
				slot("a", fmt.Sprintf(`{"sku":{"in":[%q]}}`, skuName(c, rng.IntN(skusEach))), "target", 1, "any"),
				slot("b", catSel(c2), "target", 1, "cheapest"),
				slot("c", catSel(c3), "target", 1, "any"),
			}, fmt.Sprintf(`{"type":"bundle_price","amount":%d}`, 500+rng.IntN(1000)), "}")
		case 4:
			add(i, []string{slot("p", catSel(c), "target", 3+2*rng.IntN(2), "any")}, pct("p"), fmt.Sprintf(`,"exclusivity_group":"tier-%s"}`, catName(c)))
		case 5:
			sel := fmt.Sprintf(`{"tags":{"any":[%q,%q]}}`, benchTags[rng.IntN(12)], benchTags[rng.IntN(12)])
			add(i, []string{slot("item", sel, "target", 1, "any")}, pct("item"),
				`},"eligibility":{"all":[{"day_of_week":{"in":["mon","tue","wed","thu","fri"]}},{"time_of_day":{"from":"11:00","to":"15:00"}}]}`)
		case 6:
			sel := fmt.Sprintf(`{"all":[%s,{"attribute":{"name":"size","eq":"L"}}]}`, catSel(c-c%8))
			add(i, []string{slot("item", sel, "target", 1, "any")}, fmt.Sprintf(`{"type":"unit_price","slot":"item","amount":%d}`, 100+rng.IntN(300)), "}")
		case 7:
			sel := fmt.Sprintf(`{"all":[{"unit_price":{"gte":1000}},%s]}`, catSel(c))
			add(i, []string{slot("item", sel, "target", 1, "most_expensive")}, pct("item"), `,"stackable":true}`)
		case 8:
			sel := fmt.Sprintf(`{"brand":{"in":["b%d"]}}`, rng.IntN(10))
			add(i, []string{slot("item", sel, "target", 1, "any")}, pct("item"),
				fmt.Sprintf(`},"eligibility":{"not":{"branch":{"in":["B%02d"]}}}`, rng.IntN(20)))
		case 9:
			add(i, []string{slot("item", catSel(c), "target", 1, "any")}, pct("item"),
				`,"customer_limit":{"count":1,"window_hours":720}},"eligibility":{"customer.visits_this_month":{"gte":2}}`)
		}
	}
	for i := keyed; i < keyed+spec.fallback; i++ {
		sel := fmt.Sprintf(`{"unit_price":{"gte":%d}}`, 1000+rng.IntN(3000))
		if i%2 == 1 {
			sel = fmt.Sprintf(`{"not":%s}`, catSel(cat()))
		}
		add(i, []string{slot("item", sel, "target", 1, "any")}, pct("item"), "}")
	}
	for i := keyed + spec.fallback; i < spec.rules; i++ {
		benefit := fmt.Sprintf(`{"type":"order_amount_off","amount":%d}`, 100+rng.IntN(500))
		extra := fmt.Sprintf(`,"stackable":true},"requires":{"items_subtotal":{"gte":%d}}`, 2000+rng.IntN(8000))
		if i%2 == 1 {
			benefit = fmt.Sprintf(`{"type":"order_percent_off","basis_points":%d}`, 500+rng.IntN(1000))
			extra = `,"exclusivity_group":"loyalty"},"eligibility":{"customer.visits_this_month":{"eq":2}}`
		}
		add(i, nil, benefit, extra)
	}
	for i := range rules {
		rules[i] += "}"
	}
	return []byte(`{"schema_version":1,"rules":[` + strings.Join(rules, ",") + `]}`)
}

// genCart: n lines over 6 categories.
func genCart(n int, seed uint64) []Line {
	rng := rand.New(rand.NewPCG(seed, 2))
	cats := make([]int, 6)
	for i := range cats {
		cats[i] = rng.IntN(nCats)
	}
	lines := make([]Line, n)
	for i := range lines {
		lines[i] = Line{Item: catalogItem(cats[i%6], rng.IntN(skusEach)), Qty: 1 + rng.IntN(3)}
	}
	return lines
}

var (
	specRepresentative = versionSpec{rules: 500, fallback: 10, cartWide: 20, seed: 1}
	specFallback100    = versionSpec{rules: 2000, fallback: 100, cartWide: 40, seed: 2}
	specCartWideHeavy  = versionSpec{rules: 2000, fallback: 20, cartWide: 400, seed: 3}
)

var (
	fixtureOnce sync.Map // name -> *Snapshot
)

func snapshotFor(tb testing.TB, name string, spec versionSpec) *Snapshot {
	if s, ok := fixtureOnce.Load(name); ok {
		return s.(*Snapshot)
	}
	s, err := Compile(genVersion(spec))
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
		spec versionSpec
	}{{"500-representative", specRepresentative}, {"2000-fallback100", specFallback100}, {"2000-cartwide-heavy", specCartWideHeavy}} {
		doc := genVersion(tc.spec)
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := Compile(doc); err != nil {
					b.Fatal(err)
				}
			}
			percentiles(b, 300, func() { _, _ = Compile(doc) })
		})
	}
}

// Candidate lookup for a 30-line cart, scratch reused (one per goroutine).
func BenchmarkCandidates(b *testing.B) {
	for _, tc := range []struct {
		name string
		spec versionSpec
	}{{"500-representative", specRepresentative}, {"2000-fallback100", specFallback100}, {"2000-cartwide-heavy", specCartWideHeavy}} {
		s := snapshotFor(b, tc.name, tc.spec)
		carts := make([][]Line, 64)
		for i := range carts {
			carts[i] = genCart(30, uint64(i))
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
	s := snapshotFor(b, "500-representative", specRepresentative)
	cart := genCart(30, 7)
	ctx, err := NewEvalContext(EvalInput{
		At: time.Date(2027, 4, 14, 12, 30, 0, 0, time.UTC), Location: time.UTC, Branch: "B03", Channel: "app", Lines: cart,
		Facts: &CustomerFacts{VisitsThisMonth: 2, Redemptions: map[string][]time.Time{"R0009": {time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)}}},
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
	in := EvalInput{At: noon, Location: loc, Lines: genCart(30, 9), Facts: &CustomerFacts{}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := NewEvalContext(in); err != nil {
			b.Fatal(err)
		}
	}
}

// ---- enforced allocation targets ---------------------------------------------------

func TestLookupAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec versionSpec
	}{{"500-representative", specRepresentative}, {"2000-fallback100", specFallback100}, {"2000-cartwide-heavy", specCartWideHeavy}} {
		s := snapshotFor(t, tc.name, tc.spec)
		cart := genCart(30, 11)
		sc := s.NewScratch()
		if a := testing.AllocsPerRun(200, func() { s.Candidates(cart, sc) }); a > 2 {
			t.Errorf("%s: %.1f allocs per lookup, limit 2", tc.name, a)
		}
	}
}

func TestEligibleZeroAllocations(t *testing.T) {
	s := snapshotFor(t, "500-representative", specRepresentative)
	cart := genCart(30, 7)
	ctx := evalCtx(t, EvalInput{At: noon, Location: time.UTC, Branch: "B03", Channel: "app", Lines: cart,
		Facts: &CustomerFacts{VisitsThisMonth: 2, Redemptions: map[string][]time.Time{"R0009": {noon.Add(-time.Hour)}}}})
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
		spec versionSpec
	}{{"500-representative", specRepresentative}, {"2000-fallback100", specFallback100}, {"2000-cartwide-heavy", specCartWideHeavy}} {
		s := snapshotFor(t, tc.name, tc.spec)
		if s.Len() != tc.spec.rules || s.FallbackRules() != tc.spec.fallback || s.CartWideRules() != tc.spec.cartWide {
			t.Errorf("%s: rules %d fallback %d cart-wide %d", tc.name, s.Len(), s.FallbackRules(), s.CartWideRules())
		}
		if len(genVersion(tc.spec)) > MaxPayloadBytes {
			t.Errorf("%s exceeds the payload limit", tc.name)
		}
	}
}
