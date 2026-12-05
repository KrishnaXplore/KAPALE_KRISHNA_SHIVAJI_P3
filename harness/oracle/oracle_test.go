package oracle_test

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"

	"p3/harness/generator"
	"p3/harness/oracle"
	"p3/harness/par"
	"p3/internal/pricing"
	"p3/internal/rules"
)

var (
	carts    = flag.Int("oracle.carts", 10000, "seeded small carts to compare")
	sepCarts = flag.Int("oracle.separable", 8000, "further carts meeting the opt.decompose precondition")
	first    = flag.Uint64("oracle.first", 0, "first seed")
	units    = flag.Int("oracle.units", generator.OracleLimits.MaxUnits, "max cart units")
	nrule    = flag.Int("oracle.rules", generator.OracleLimits.MaxRules, "max rules per version")
	workers  = flag.Int("oracle.workers", 0, "parallel workers (0: GOMAXPROCS)")
)

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

type variant struct {
	name string
	opt  pricing.Options
}

// Exactness is checked with an unlimited work budget: the question here is
// whether the algorithm is right. How often a cart needs more than the
// default budget is a proof-rate question (Phase 2 §5); it is counted and
// logged per variant, never hidden.
const unlimited = 1 << 40

var variants = []variant{
	{"v1", pricing.Options{SearchVersion: pricing.SearchV1PerUnit, WorkBudget: unlimited}},
	{"v1-noprune", pricing.Options{SearchVersion: pricing.SearchV1PerUnit, NoPrune: true, WorkBudget: unlimited}},
	{"v2-unitclass", pricing.Options{SearchVersion: pricing.SearchV2UnitClass, WorkBudget: unlimited}},
	{"v2-noprune", pricing.Options{SearchVersion: pricing.SearchV2UnitClass, NoPrune: true, WorkBudget: unlimited}},
	{"v3-decompose", pricing.Options{SearchVersion: pricing.SearchV3Decompose, WorkBudget: unlimited}},
}

// Production branch-and-bound matches the exhaustive oracle on seeded small
// carts: same total, same applied rules with counts, same canonical unit
// assignment, under every search version with pruning on and off. Rejection
// reasons must agree with the oracle's exhaustive evidence.
func TestMatchesOracle(t *testing.T) {
	n := *carts
	if testing.Short() {
		n = 1000
	}
	var stats struct{ cases, tooLarge, ties, combos, valid, discounted, multiRule int }
	reasons := map[string]int{}
	overBudget := make([]int, len(variants))
	maxWork := make([]int, len(variants))
	decomposed := make([]int, len(variants))
	nsep := *sepCarts
	if testing.Short() {
		nsep = 1000
	}
	// The general population, then a separable one that meets the
	// opt.decompose precondition (seeds continue, so each case is unique).
	// Cases run on every core; results are combined in seed order.
	type caseResult struct {
		fail                       string
		tooLarge                   bool
		combos, valid              int
		tie, discounted, multiRule bool
		over, decomposed           []bool
		work                       []int
		reasons                    []string // v1 rejection reasons
	}
	results := par.Map(n+nsep, *workers, func(_, i int) (r caseResult) {
		seed := *first + uint64(i)
		c := generator.Small(seed, generator.SmallLimits{MaxUnits: *units, MaxRules: *nrule, Separable: i >= n})
		snap, err := rules.Compile(c.Rules)
		if err != nil {
			r.fail = fmt.Sprintf("seed %d: %v", seed, err)
			return
		}
		want, err := oracle.Solve(snap, c.Input)
		if errors.Is(err, oracle.ErrTooLarge) {
			r.tooLarge = true
			return
		}
		if err != nil {
			r.fail = fmt.Sprintf("seed %d: oracle: %v", seed, err)
			return
		}
		r.combos, r.valid = want.Combinations, want.Valid
		r.tie, r.discounted, r.multiRule = want.AtOptimum > 1, len(want.Applied) > 0, len(want.Applied) > 1
		r.over, r.decomposed, r.work = make([]bool, len(variants)), make([]bool, len(variants)), make([]int, len(variants))
		for vi, v := range variants {
			got, err := pricing.Price(pricing.Request{Rules: snap, Input: c.Input}, v.opt)
			if err != nil {
				r.fail = fmt.Sprintf("seed %d %s: %v\n%s", seed, v.name, err, describe(c))
				return
			}
			r.over[vi] = got.Stats.Work > pricing.DefaultWorkBudget
			r.work[vi] = got.Stats.Work
			r.decomposed[vi] = got.Stats.Components > 0
			if err := pricing.CheckMoney(got); err != nil {
				r.fail = fmt.Sprintf("seed %d %s: %v\n%s", seed, v.name, err, describe(c))
				return
			}
			if g, w := winner(got), oracleWinner(want); got.Total != want.Total || g != w {
				r.fail = fmt.Sprintf("seed %d %s:\n got  %d %s\n want %d %s\n%s", seed, v.name, got.Total, g, want.Total, w, describe(c))
				return
			}
			for _, rj := range got.Rejected {
				bw, has := want.BestWith[rj.RuleID]
				ok := true
				switch rj.Reason {
				case pricing.ReasonTieBreak:
					ok = has && bw == want.Total
				case pricing.ReasonWorseTotal:
					ok = has && bw > want.Total
				case pricing.ReasonNoMatchingUnits:
					ok = !has
				case pricing.ReasonNotSelected:
					// No evidence claimed. Without pruning the search sees
					// every valid candidate, so it must not miss evidence.
					ok = !v.opt.NoPrune || !has
				}
				if !ok {
					r.fail = fmt.Sprintf("seed %d %s: %s rejected %s, oracle best with it %d (has %v), total %d\n%s",
						seed, v.name, rj.RuleID, rj.Reason, bw, has, want.Total, describe(c))
					return
				}
				if v.name == "v1" {
					r.reasons = append(r.reasons, rj.Reason)
				}
			}
		}
		return
	})
	for _, r := range results {
		if r.fail != "" {
			t.Fatal(r.fail)
		}
		if r.tooLarge {
			stats.tooLarge++
			continue
		}
		stats.cases++
		stats.combos += r.combos
		stats.valid += r.valid
		stats.ties += b2i(r.tie)
		stats.discounted += b2i(r.discounted)
		stats.multiRule += b2i(r.multiRule)
		for vi := range variants {
			overBudget[vi] += b2i(r.over[vi])
			maxWork[vi] = max(maxWork[vi], r.work[vi])
			decomposed[vi] += b2i(r.decomposed[vi])
		}
		for _, x := range r.reasons {
			reasons[x]++
		}
	}
	t.Logf("cases %d (skipped too large %d), oracle combinations %d, valid %d", stats.cases, stats.tooLarge, stats.combos, stats.valid)
	t.Logf("winners with a discount %d, with 2+ rules %d, tie-break decided %d", stats.discounted, stats.multiRule, stats.ties)
	for vi, v := range variants {
		t.Logf("%-13s carts over the default work budget %d, max work %d, decomposed %d", v.name, overBudget[vi], maxWork[vi], decomposed[vi])
	}
	keys := make([]string, 0, len(reasons))
	for k := range reasons {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		t.Logf("reason %-20s %d", k, reasons[k])
	}
	if stats.tooLarge*100 > n+nsep {
		t.Errorf("%d of %d cases too large for the oracle", stats.tooLarge, n+nsep)
	}
}

func winner(r *pricing.Result) string {
	var b strings.Builder
	for _, a := range r.Applied {
		fmt.Fprintf(&b, "%s×%d%v ", a.RuleID, a.Count, a.Slots)
	}
	return b.String()
}

func oracleWinner(r *oracle.Result) string {
	var b strings.Builder
	for _, a := range r.Applied {
		fmt.Fprintf(&b, "%s×%d%v ", a.RuleID, a.Count, a.Slots)
	}
	return b.String()
}

func describe(c generator.Case) string {
	var b strings.Builder
	for i, l := range c.Input.Lines {
		fmt.Fprintf(&b, "  line %d: %s/%s %d × %d\n", i, l.Item.SKU, l.Item.Category, l.Item.UnitPrice, l.Qty)
	}
	b.WriteString("  " + string(c.Rules))
	return b.String()
}
