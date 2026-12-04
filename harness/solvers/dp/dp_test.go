package dp_test

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"

	"p3/harness/generator"
	"p3/harness/oracle"
	"p3/harness/solvers/dp"
	"p3/internal/rules"
)

var (
	carts    = flag.Int("dp.carts", 10000, "seeded small carts to compare (general population)")
	sepCarts = flag.Int("dp.separable", 2000, "further carts from the separable population")
)

// The DP solver matches the exhaustive oracle on seeded small carts: same
// total, same applied rules with counts, same canonical unit assignment.
func TestMatchesOracle(t *testing.T) {
	n, nsep := *carts, *sepCarts
	if testing.Short() {
		n, nsep = 1000, 200
	}
	var compared, tooLarge, maxStates, hits, states int
	for i := 0; i < n+nsep; i++ {
		seed := uint64(i)
		c := generator.Small(seed, generator.SmallLimits{MaxUnits: generator.OracleLimits.MaxUnits, MaxRules: generator.OracleLimits.MaxRules, Separable: i >= n})
		snap, err := rules.Compile(c.Rules)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		want, err := oracle.Solve(snap, c.Input)
		if errors.Is(err, oracle.ErrTooLarge) {
			tooLarge++
			continue
		}
		if err != nil {
			t.Fatalf("seed %d oracle: %v", seed, err)
		}
		got, err := dp.Solve(snap, c.Input, dp.Options{})
		if err != nil {
			t.Fatalf("seed %d dp: %v", seed, err)
		}
		if g, w := dpWinner(got), oracleWinner(want); got.Total != want.Total || g != w {
			t.Fatalf("seed %d:\n got  %d %s\n want %d %s\n%s", seed, got.Total, g, want.Total, w, describe(c))
		}
		compared++
		states += got.Stats.States
		hits += got.Stats.Hits
		maxStates = max(maxStates, got.Stats.States)
	}
	t.Logf("compared %d carts (oracle too large: %d); states total %d, hits %d, max states per cart %d", compared, tooLarge, states, hits, maxStates)
}

func dpWinner(r *dp.Result) string {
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
