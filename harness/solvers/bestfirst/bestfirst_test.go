package bestfirst_test

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"

	"p3/harness/generator"
	"p3/harness/oracle"
	"p3/harness/par"
	"p3/harness/solvers/bestfirst"
	"p3/internal/pricing"
	"p3/internal/rules"
)

var (
	carts    = flag.Int("bf.carts", 10000, "seeded small carts to compare (general population)")
	sepCarts = flag.Int("bf.separable", 2000, "further carts from the separable population")
	workers  = flag.Int("bf.workers", 0, "parallel workers (0: GOMAXPROCS)")
)

const unlimited = 1 << 40

// Best-first matches the exhaustive oracle on seeded small carts: total,
// applied rules with counts, canonical unit assignment and rejection
// reasons, under search versions 1 and 2, pruning on and off.
func TestMatchesOracle(t *testing.T) {
	n, nsep := *carts, *sepCarts
	if testing.Short() {
		n, nsep = 1000, 200
	}
	variants := []struct {
		name string
		opt  pricing.Options
	}{
		{"v1", pricing.Options{SearchVersion: pricing.SearchV1PerUnit, WorkBudget: unlimited}},
		{"v2", pricing.Options{SearchVersion: pricing.SearchV2UnitClass, WorkBudget: unlimited}},
		{"v2-noprune", pricing.Options{SearchVersion: pricing.SearchV2UnitClass, WorkBudget: unlimited, NoPrune: true}},
	}
	type caseResult struct {
		fail     string
		tooLarge bool
		peak     int
	}
	results := par.Map(n+nsep, *workers, func(_, i int) (r caseResult) {
		seed := uint64(i)
		c := generator.Small(seed, generator.SmallLimits{MaxUnits: generator.OracleLimits.MaxUnits, MaxRules: generator.OracleLimits.MaxRules, Separable: i >= n})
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
			r.fail = fmt.Sprintf("seed %d oracle: %v", seed, err)
			return
		}
		req := pricing.Request{Rules: snap, Input: c.Input}
		for _, v := range variants {
			got, st, err := bestfirst.Solve(req, bestfirst.Options{Pricing: v.opt})
			if err != nil {
				r.fail = fmt.Sprintf("seed %d %s: %v", seed, v.name, err)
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
				}
				if !ok {
					r.fail = fmt.Sprintf("seed %d %s: %s rejected %s, oracle best with it %d (has %v), total %d", seed, v.name, rj.RuleID, rj.Reason, bw, has, want.Total)
					return
				}
			}
			r.peak = max(r.peak, st.PeakFrontier)
		}
		return
	})
	compared, tooLarge, peak := 0, 0, 0
	for _, r := range results {
		if r.fail != "" {
			t.Fatal(r.fail)
		}
		if r.tooLarge {
			tooLarge++
			continue
		}
		compared++
		peak = max(peak, r.peak)
	}
	t.Logf("compared %d carts (oracle too large: %d); peak frontier %d", compared, tooLarge, peak)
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
