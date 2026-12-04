package generator

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"p3/internal/rules"
)

// Case is one seeded pricing problem: a rule version and a cart with its
// evaluation context.
type Case struct {
	Seed  uint64
	Rules []byte
	Input rules.EvalInput
}

// SmallLimits bound the small cases so the exhaustive oracle stays fast.
type SmallLimits struct {
	MaxUnits int // cart units, at least 1
	MaxRules int // rules in the version, at least 1
	// Separable draws cases that meet the opt.decompose precondition: each
	// rule's selectors stay within one category, no standalone rules, no
	// stage-3 ranges, and order rules never share a group with item rules.
	Separable bool
}

// SeparableLimits draw oracle cases for opt.decompose.
var SeparableLimits = SmallLimits{MaxUnits: 6, MaxRules: 5, Separable: true}

// OracleLimits are the default bounds for oracle comparison.
var OracleLimits = SmallLimits{MaxUnits: 6, MaxRules: 5}

var smallItems = []rules.Item{
	{SKU: "a1", Category: "a", Brand: "x", Tags: []string{"hot"}},
	{SKU: "a2", Category: "a", Brand: "y"},
	{SKU: "b1", Category: "b", Brand: "x", Tags: []string{"hot", "new"}},
	{SKU: "b2", Category: "b", Brand: "y", Tags: []string{"new"}},
	{SKU: "c1", Category: "c", Brand: "x"},
}

var smallPrices = []int64{0, 100, 150, 200, 200, 300, 500, 999, 1000}

// Small builds a small case that exercises every primitive the pricing
// contract defines: all six benefit types, all pick strategies, qualifier
// slots on item and order rules, cart.qty eligibility, stackable rules,
// exclusivity groups, standalone rules, repeat limits, stage-3 ranges (so
// thresholds interact with item discounts), zero-priced units (zero-saving
// rules) and equal prices on different lines. The same seed always gives the
// same case.
func Small(seed uint64, lim SmallLimits) Case {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	// Cart: 1-4 lines; the same SKU may appear on two lines.
	var lines []rules.Line
	units := 0
	minLines := 1
	if lim.Separable {
		minLines = 2
	}
	for n := minLines + rng.IntN(5-minLines); len(lines) < n && units < lim.MaxUnits; {
		it := smallItems[rng.IntN(len(smallItems))]
		if lim.Separable && len(lines) == 1 {
			for it.Category == lines[0].Item.Category { // two categories at least
				it = smallItems[rng.IntN(len(smallItems))]
			}
		}
		it.UnitPrice = smallPrices[rng.IntN(len(smallPrices))]
		if len(lines) > 0 && rng.IntN(4) == 0 {
			it = lines[rng.IntN(len(lines))].Item // same item, another line
		}
		q := min(1+rng.IntN(3), lim.MaxUnits-units-(minLines-1-len(lines)))
		lines = append(lines, rules.Line{Item: it, Qty: q})
		units += q
	}
	nRules := 1 + rng.IntN(lim.MaxRules)
	if lim.Separable {
		nRules = min(lim.MaxRules, 3+rng.IntN(lim.MaxRules))
	}
	out := make([]string, 0, nRules)
	for i := 0; i < nRules; i++ {
		var cats []string // separable: rule i draws on the cart's i-th category, round robin
		if lim.Separable {
			var distinct []string
			for _, l := range lines {
				if !slices.Contains(distinct, l.Item.Category) {
					distinct = append(distinct, l.Item.Category)
				}
			}
			cats = []string{distinct[i%len(distinct)]}
		}
		out = append(out, smallRule(rng, i, cats))
	}
	return Case{
		Seed:  seed,
		Rules: []byte(`{"schema_version":1,"rules":[` + strings.Join(out, ",") + `]}`),
		Input: rules.EvalInput{
			At: time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC), Location: time.UTC,
			Branch: "B1", Channel: "app", Lines: lines, Facts: &rules.CustomerFacts{VisitsThisMonth: 2},
		},
	}
}

// catSel selects within one category: the category or one of its SKUs.
func catSel(rng *rand.Rand, cat string) string {
	if rng.IntN(3) == 0 {
		var skus []string
		for _, it := range smallItems {
			if it.Category == cat {
				skus = append(skus, it.SKU)
			}
		}
		return fmt.Sprintf(`{"sku":{"in":[%q]}}`, skus[rng.IntN(len(skus))])
	}
	return fmt.Sprintf(`{"category":{"in":[%q]}}`, cat)
}

func anySel(rng *rand.Rand) string {
	switch rng.IntN(6) {
	case 0:
		return fmt.Sprintf(`{"sku":{"in":[%q]}}`, smallItems[rng.IntN(len(smallItems))].SKU)
	case 1:
		return `{"brand":{"in":["x"]}}`
	case 2:
		return `{"tags":{"any":["new"]}}`
	case 3:
		return fmt.Sprintf(`{"all":[{"category":{"in":[%q]}},{"unit_price":{"gte":150}}]}`, "ab"[rng.IntN(2):][:1])
	default:
		return fmt.Sprintf(`{"category":{"in":[%q]}}`, "abc"[rng.IntN(3):][:1])
	}
}

func smallPick(rng *rand.Rand) string {
	return []string{"any", "any", "cheapest", "most_expensive"}[rng.IntN(4)]
}

func smallRule(rng *rand.Rand, i int, cats []string) string {
	sep := cats != nil
	smallSel := anySel
	if sep {
		cat := cats[rng.IntN(len(cats))]
		smallSel = func(rng *rand.Rand) string { return catSel(rng, cat) }
	}
	slot := func(name, sel string, qty int, role, pick string) string {
		return fmt.Sprintf(`{"slot":%q,"select":%s,"qty":%d,"role":%q,"pick":%q}`, name, sel, qty, role, pick)
	}
	var pattern []string
	var benefit string
	order := false
	switch rng.IntN(9) {
	case 0, 1:
		pattern = []string{slot("t", smallSel(rng), 1+rng.IntN(2), "target", smallPick(rng))}
		benefit = fmt.Sprintf(`{"type":"percent_off","slot":"t","basis_points":%d}`, []int{1000, 2500, 4000, 5000, 10000}[rng.IntN(5)])
	case 2:
		pattern = []string{slot("t", smallSel(rng), 1, "target", smallPick(rng))}
		benefit = fmt.Sprintf(`{"type":"amount_off","slot":"t","amount":%d}`, []int{50, 100, 250}[rng.IntN(3)])
	case 3:
		pattern = []string{slot("t", smallSel(rng), 1, "target", smallPick(rng))}
		benefit = fmt.Sprintf(`{"type":"unit_price","slot":"t","amount":%d}`, []int{0, 99, 150}[rng.IntN(3)])
	case 4:
		pattern = []string{slot("p", smallSel(rng), 1, "target", "any"), slot("q", smallSel(rng), 1, "target", smallPick(rng))}
		benefit = fmt.Sprintf(`{"type":"bundle_price","amount":%d}`, []int{100, 250, 400}[rng.IntN(3)])
	case 5, 6:
		// Buy X get cheapest Y free.
		pattern = []string{slot("buy", smallSel(rng), 1+rng.IntN(2), "qualifier", "any"), slot("get", smallSel(rng), 1, "target", "cheapest")}
		benefit = `{"type":"percent_off","slot":"get","basis_points":10000}`
	default:
		order = true
		if rng.IntN(3) == 0 {
			pattern = []string{slot("need", smallSel(rng), 1, "qualifier", "any")}
		}
		if rng.IntN(2) == 0 {
			benefit = fmt.Sprintf(`{"type":"order_percent_off","basis_points":%d}`, []int{500, 1000, 2000}[rng.IntN(3)])
		} else {
			benefit = fmt.Sprintf(`{"type":"order_amount_off","amount":%d}`, []int{50, 100, 300}[rng.IntN(3)])
		}
	}
	policy := fmt.Sprintf(`"priority":%d`, rng.IntN(4))
	if rng.IntN(10) < 3 {
		policy += `,"stackable":true`
	}
	if g := rng.IntN(5); g < 2 {
		prefix := "g"
		if sep && order {
			prefix = "o"
		}
		policy += fmt.Sprintf(`,"exclusivity_group":"%s%d"`, prefix, g)
	}
	if !sep && rng.IntN(12) == 0 {
		policy += `,"standalone":true`
	}
	if !order && rng.IntN(3) == 0 {
		policy += fmt.Sprintf(`,"repeat":{"max":%d}`, 1+rng.IntN(2))
	}
	extra := ""
	if !sep && rng.IntN(order2(order)) == 0 {
		switch rng.IntN(3) {
		case 0:
			extra += fmt.Sprintf(`,"requires":{"items_subtotal":{"gte":%d}}`, []int{200, 400, 800, 1200}[rng.IntN(4)])
		case 1:
			extra += fmt.Sprintf(`,"requires":{"items_subtotal":{"lt":%d}}`, []int{300, 600, 1500}[rng.IntN(3)])
		default:
			extra += fmt.Sprintf(`,"requires":{"items_subtotal":{"gte":%d,"lt":%d}}`, 200, 900)
		}
	}
	if rng.IntN(10) == 0 {
		extra += fmt.Sprintf(`,"eligibility":{"cart.qty":{"select":%s,"gte":2}}`, smallSel(rng))
	}
	if pattern == nil {
		pattern = []string{}
	}
	return fmt.Sprintf(`{"id":"R%d","name":"rule %d","pattern":[%s],"benefit":%s,"policy":{%s}%s}`,
		i, i, strings.Join(pattern, ","), benefit, policy, extra)
}

// order2: order rules carry a stage-3 range more often than item rules.
func order2(order bool) int {
	if order {
		return 2
	}
	return 5
}
