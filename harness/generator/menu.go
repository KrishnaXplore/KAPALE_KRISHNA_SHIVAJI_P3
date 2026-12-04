// Package generator builds deterministic rule versions and carts for
// benchmarks, the oracle comparison and the solver comparison. Every
// generator takes an explicit seed; nothing reads the clock or global
// randomness, so a seed always yields the same bytes.
package generator

import (
	"fmt"
	"math/rand/v2"
	"strings"

	"p3/internal/rules"
)

// Menu catalog (Phase 1 benchmarks).
//
// A menu-like catalog: 40 categories × 10 SKUs, 10 brands, 12 tags, sizes on
// drink categories. Rule versions mix every keyed selector shape plus a set
// number of fallback rules (unkeyed selectors) and cart-wide rules (empty
// pattern). Carts touch 6 categories, as a restaurant order does.

const (
	NumCategories   = 40
	SKUsPerCategory = 10
)

var Tags = []string{"vegan", "spicy", "kids", "hot", "cold", "new", "seasonal", "gluten-free", "halal", "organic", "combo", "promo"}

func CategoryName(c int) string { return fmt.Sprintf("c%02d", c) }
func SKUName(c, s int) string   { return fmt.Sprintf("c%02d-s%d", c, s) }
func IsDrinks(c int) bool       { return c%8 == 0 }
func Price(c, s int) int64      { return int64(100 + (c*37+s*91)%4900) }

func CatalogItem(c, s int) rules.Item {
	it := rules.Item{SKU: SKUName(c, s), Category: CategoryName(c), Brand: fmt.Sprintf("b%d", (c*7+s)%10), UnitPrice: Price(c, s)}
	it.Tags = []string{Tags[(c+s)%12]}
	if (c*s)%3 == 0 {
		it.Tags = append(it.Tags, Tags[(c*5+s)%12])
	}
	if IsDrinks(c) {
		it.Attrs = []rules.Attr{{Name: "size", Value: []string{"S", "M", "L"}[s%3]}}
	}
	return it
}

type VersionSpec struct {
	Rules, Fallback, CartWide int
	Seed                      uint64
}

func Version(spec VersionSpec) []byte {
	rng := rand.New(rand.NewPCG(spec.Seed, 1))
	cat := func() int { return rng.IntN(NumCategories) }
	keyed := spec.Rules - spec.Fallback - spec.CartWide
	out := make([]string, 0, spec.Rules)
	slot := func(name, sel, role string, qty int, pick string) string {
		return fmt.Sprintf(`{"slot":%q,"select":%s,"qty":%d,"role":%q,"pick":%q}`, name, sel, qty, role, pick)
	}
	catSel := func(c int) string { return fmt.Sprintf(`{"category":{"in":[%q]}}`, CategoryName(c)) }
	add := func(i int, pattern []string, benefit, extra string) {
		r := fmt.Sprintf(`{"id":"R%04d","name":"rule %d","pattern":[%s],"benefit":%s,"policy":{"priority":%d%s`,
			i, i, strings.Join(pattern, ","), benefit, rng.IntN(21)-10, extra)
		out = append(out, r)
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
			s := rng.IntN(SKUsPerCategory)
			sel := fmt.Sprintf(`{"sku":{"in":[%q,%q,%q]}}`, SKUName(c, s), SKUName(c, (s+1)%SKUsPerCategory), SKUName(c, (s+2)%SKUsPerCategory))
			add(i, []string{slot("item", sel, "target", 1, "any")}, fmt.Sprintf(`{"type":"amount_off","slot":"item","amount":%d}`, 50+rng.IntN(200)), "}")
		case 2:
			add(i, []string{slot("buy", catSel(c), "qualifier", 2, "any"), slot("get", catSel(c), "target", 1, "cheapest")},
				`{"type":"percent_off","slot":"get","basis_points":10000}`, `,"exclusivity_group":"bxgy"}`)
		case 3:
			c2, c3 := cat(), cat()
			add(i, []string{
				slot("a", fmt.Sprintf(`{"sku":{"in":[%q]}}`, SKUName(c, rng.IntN(SKUsPerCategory))), "target", 1, "any"),
				slot("b", catSel(c2), "target", 1, "cheapest"),
				slot("c", catSel(c3), "target", 1, "any"),
			}, fmt.Sprintf(`{"type":"bundle_price","amount":%d}`, 500+rng.IntN(1000)), "}")
		case 4:
			add(i, []string{slot("p", catSel(c), "target", 3+2*rng.IntN(2), "any")}, pct("p"), fmt.Sprintf(`,"exclusivity_group":"tier-%s"}`, CategoryName(c)))
		case 5:
			sel := fmt.Sprintf(`{"tags":{"any":[%q,%q]}}`, Tags[rng.IntN(12)], Tags[rng.IntN(12)])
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
	for i := keyed; i < keyed+spec.Fallback; i++ {
		sel := fmt.Sprintf(`{"unit_price":{"gte":%d}}`, 1000+rng.IntN(3000))
		if i%2 == 1 {
			sel = fmt.Sprintf(`{"not":%s}`, catSel(cat()))
		}
		add(i, []string{slot("item", sel, "target", 1, "any")}, pct("item"), "}")
	}
	for i := keyed + spec.Fallback; i < spec.Rules; i++ {
		benefit := fmt.Sprintf(`{"type":"order_amount_off","amount":%d}`, 100+rng.IntN(500))
		extra := fmt.Sprintf(`,"stackable":true},"requires":{"items_subtotal":{"gte":%d}}`, 2000+rng.IntN(8000))
		if i%2 == 1 {
			benefit = fmt.Sprintf(`{"type":"order_percent_off","basis_points":%d}`, 500+rng.IntN(1000))
			extra = `,"exclusivity_group":"loyalty"},"eligibility":{"customer.visits_this_month":{"eq":2}}`
		}
		add(i, nil, benefit, extra)
	}
	for i := range out {
		out[i] += "}"
	}
	return []byte(`{"schema_version":1,"rules":[` + strings.Join(out, ",") + `]}`)
}

// Cart: n lines over 6 categories.
func Cart(n int, seed uint64) []rules.Line {
	rng := rand.New(rand.NewPCG(seed, 2))
	cats := make([]int, 6)
	for i := range cats {
		cats[i] = rng.IntN(NumCategories)
	}
	lines := make([]rules.Line, n)
	for i := range lines {
		lines[i] = rules.Line{Item: CatalogItem(cats[i%6], rng.IntN(SKUsPerCategory)), Qty: 1 + rng.IntN(3)}
	}
	return lines
}

var (
	Representative = VersionSpec{Rules: 500, Fallback: 10, CartWide: 20, Seed: 1}
	Fallback100    = VersionSpec{Rules: 2000, Fallback: 100, CartWide: 40, Seed: 2}
	CartWideHeavy  = VersionSpec{Rules: 2000, Fallback: 20, CartWide: 400, Seed: 3}
)
