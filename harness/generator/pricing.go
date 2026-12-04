package generator

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"p3/internal/rules"
)

// Pricing corpora (docs/ALGORITHM.md §4, Benchmark corpora). A version has
// Rules rules over a menu catalog; at the request's branch, each cart
// category has Matches eligible item rules, so a line is matched by about
// Matches rules. The remaining rules belong to other branches: they are
// retrieved and filtered by stage 1 as in production, but never searched.
//
// The Phase 1 index fixture (Representative) is not a pricing workload:
// its carts are matched by about 150 rules each, which places it beyond
// the adversarial corpus for pricing.
type PricingSpec struct {
	Name    string
	Rules   int  // total rules in the version
	Lines   int  // cart lines
	Matches int  // eligible item rules per cart category (≈ matches per line)
	Orders  int  // eligible order rules
	MaxQty  int  // max units per line
	Coupled bool // adversarial: thresholds on most rules couple all components
	Seed    uint64
}

// Corpora used by the solver comparison and the latency targets.
var (
	PricingRepresentative = PricingSpec{Name: "representative", Rules: 500, Lines: 30, Matches: 1, Orders: 2, MaxQty: 3, Seed: 11}
	PricingDense          = PricingSpec{Name: "dense", Rules: 500, Lines: 30, Matches: 10, Orders: 4, MaxQty: 3, Seed: 12}
	PricingAdversarial    = PricingSpec{Name: "adversarial", Rules: 500, Lines: 30, Matches: 6, Orders: 6, MaxQty: 8, Coupled: true, Seed: 13}
)

const (
	pricingCats      = 40
	cartCats         = 6
	requestBranch    = "B00"
	pricingDrinksCat = 0 // c00 holds drinks (bundles pair a main with a drink)
)

// PricingAt is the evaluation time of every corpus request.
var PricingAt = time.Date(2027, 4, 14, 12, 30, 0, 0, time.UTC)

// PricingVersion builds the rule version of spec.
func PricingVersion(spec PricingSpec) []byte {
	rng := rand.New(rand.NewPCG(spec.Seed, 3))
	var out []string
	id := 0
	add := func(branch string, pattern []string, benefit, policy, extra string) {
		out = append(out, fmt.Sprintf(`{"id":"P%04d","name":"promo %d","availability":{"branches":[%q]},"pattern":[%s],"benefit":%s,"policy":{%s}%s}`,
			id, id, branch, strings.Join(pattern, ","), benefit, policy, extra))
		id++
	}
	slot := func(name, sel string, qty int, role, pick string) string {
		return fmt.Sprintf(`{"slot":%q,"select":%s,"qty":%d,"role":%q,"pick":%q}`, name, sel, qty, role, pick)
	}
	catSel := func(c int) string { return fmt.Sprintf(`{"category":{"in":[%q]}}`, CategoryName(c)) }
	threshold := func() string {
		if !spec.Coupled || rng.IntN(3) == 0 {
			return ""
		}
		return fmt.Sprintf(`,"requires":{"items_subtotal":{"gte":%d}}`, 2000+rng.IntN(20)*500)
	}
	itemRule := func(c int, branch string) {
		prio := fmt.Sprintf(`"priority":%d`, rng.IntN(10))
		switch k := rng.IntN(20); {
		case k < 6: // percent off a category
			add(branch, []string{slot("item", catSel(c), 1, "target", "any")},
				fmt.Sprintf(`{"type":"percent_off","slot":"item","basis_points":%d}`, 500+rng.IntN(8)*500), prio, threshold())
		case k < 9: // amount off some SKUs
			s := rng.IntN(SKUsPerCategory)
			sel := fmt.Sprintf(`{"sku":{"in":[%q,%q,%q]}}`, SKUName(c, s), SKUName(c, (s+1)%SKUsPerCategory), SKUName(c, (s+2)%SKUsPerCategory))
			add(branch, []string{slot("item", sel, 1, "target", "any")},
				fmt.Sprintf(`{"type":"amount_off","slot":"item","amount":%d}`, 50+rng.IntN(20)*25), prio, threshold())
		case k < 12: // buy N get cheapest free
			add(branch, []string{slot("buy", catSel(c), 1+rng.IntN(2), "qualifier", "any"), slot("get", catSel(c), 1, "target", "cheapest")},
				`{"type":"percent_off","slot":"get","basis_points":10000}`, prio+`,"exclusivity_group":"bxgy"`, threshold())
		case k < 14: // meal deal: this category + a drink
			add(branch, []string{slot("main", catSel(c), 1, "target", "any"), slot("drink", catSel(pricingDrinksCat), 1, "target", "cheapest")},
				fmt.Sprintf(`{"type":"bundle_price","amount":%d}`, 500+rng.IntN(10)*100), prio, threshold())
		case k < 16: // tier: 3 for X% in a per-category group
			add(branch, []string{slot("p", catSel(c), 3, "target", "any")},
				fmt.Sprintf(`{"type":"percent_off","slot":"p","basis_points":%d}`, 1000+rng.IntN(3)*500),
				prio+fmt.Sprintf(`,"exclusivity_group":"tier-%s","repeat":{"max":1}`, CategoryName(c)), threshold())
		case k < 18: // stackable small amount
			add(branch, []string{slot("item", catSel(c), 1, "target", "any")},
				fmt.Sprintf(`{"type":"amount_off","slot":"item","amount":%d}`, 20+rng.IntN(5)*10), prio+`,"stackable":true`, threshold())
		default: // fixed price for a SKU
			add(branch, []string{slot("item", fmt.Sprintf(`{"sku":{"in":[%q]}}`, SKUName(c, rng.IntN(SKUsPerCategory))), 1, "target", "any")},
				fmt.Sprintf(`{"type":"unit_price","slot":"item","amount":%d}`, 100+rng.IntN(10)*50), prio, threshold())
		}
	}
	// Eligible rules: Matches per category at the request branch.
	for c := 0; c < pricingCats; c++ {
		for m := 0; m < spec.Matches; m++ {
			itemRule(c, requestBranch)
		}
	}
	for o := 0; o < spec.Orders; o++ {
		prio := fmt.Sprintf(`"priority":%d`, rng.IntN(10))
		switch o % 3 {
		case 0:
			add(requestBranch, nil, fmt.Sprintf(`{"type":"order_amount_off","amount":%d}`, 200+rng.IntN(8)*100), prio+`,"stackable":true`,
				fmt.Sprintf(`,"requires":{"items_subtotal":{"gte":%d}}`, 3000+rng.IntN(10)*1000))
		case 1:
			add(requestBranch, nil, fmt.Sprintf(`{"type":"order_percent_off","basis_points":%d}`, 500+rng.IntN(4)*250), prio+`,"exclusivity_group":"loyalty"`,
				`,"eligibility":{"customer.visits_this_month":{"gte":2}}`)
		default:
			add(requestBranch, []string{slot("need", catSel(pricingDrinksCat), 1, "qualifier", "any")},
				fmt.Sprintf(`{"type":"order_amount_off","amount":%d}`, 100+rng.IntN(5)*50), prio+`,"stackable":true`,
				fmt.Sprintf(`,"requires":{"items_subtotal":{"lt":%d}}`, 6000+rng.IntN(10)*1000))
		}
	}
	// The rest: other branches (ineligible here).
	for len(out) < spec.Rules {
		itemRule(rng.IntN(pricingCats), fmt.Sprintf("B%02d", 1+rng.IntN(19)))
	}
	if len(out) > spec.Rules {
		panic(fmt.Sprintf("generator: %s needs %d eligible rules but has %d in total", spec.Name, len(out), spec.Rules))
	}
	return []byte(`{"schema_version":1,"rules":[` + strings.Join(out, ",") + `]}`)
}

// PricingInput builds cart `seed` of spec at the request branch: Lines
// lines over six categories (always including drinks), quantities
// 1..MaxQty, a customer with two visits this month.
func PricingInput(spec PricingSpec, seed uint64) rules.EvalInput {
	rng := rand.New(rand.NewPCG(spec.Seed, 4+seed))
	cats := []int{pricingDrinksCat}
	for len(cats) < cartCats {
		c := 1 + rng.IntN(pricingCats-1)
		dup := false
		for _, x := range cats {
			dup = dup || x == c
		}
		if !dup {
			cats = append(cats, c)
		}
	}
	lines := make([]rules.Line, spec.Lines)
	for i := range lines {
		lines[i] = rules.Line{Item: CatalogItem(cats[i%cartCats], rng.IntN(SKUsPerCategory)), Qty: 1 + rng.IntN(spec.MaxQty)}
	}
	return rules.EvalInput{
		At: PricingAt, Location: time.UTC, Branch: requestBranch, Channel: "app", Lines: lines,
		Facts: &rules.CustomerFacts{VisitsThisMonth: 2},
	}
}
