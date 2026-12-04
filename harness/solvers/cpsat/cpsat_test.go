package cpsat_test

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/harness/oracle"
	"p3/harness/solvers/cpsat"
	"p3/internal/rules"
)

var (
	carts    = flag.Int("cpsat.carts", 2000, "seeded small carts to compare (general population)")
	sepCarts = flag.Int("cpsat.separable", 500, "further carts from the separable population")
	workers  = flag.Int("cpsat.workers", 8, "CP-SAT workers")
)

// python is the interpreter with OR-Tools: $P3_CPSAT_PYTHON, else the
// repository venv made by scripts/cpsat-setup.sh.
func python(t *testing.T) string {
	if p := os.Getenv("P3_CPSAT_PYTHON"); p != "" {
		return p
	}
	p, _ := filepath.Abs("../../../.cache/cpsat-venv/bin/python")
	if _, err := os.Stat(p); err != nil {
		t.Skip("CP-SAT environment missing: run scripts/cpsat-setup.sh or set P3_CPSAT_PYTHON")
	}
	return p
}

// On every supported seeded small cart the CP-SAT model proves the oracle's
// price; where it also proves the tie-break, the winner and its canonical
// unit assignment equal the oracle's. Unsupported cases are counted by kind.
func TestMatchesOracle(t *testing.T) {
	s, err := cpsat.Start(python(t), "model.py")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n, nsep := *carts, *sepCarts
	if testing.Short() {
		n, nsep = 300, 100
	}
	unsupported := map[string]int{}
	var compared, winners, tooLarge, maxVars int
	var peakRSS int64
	var wall time.Duration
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
		got, err := s.Solve(snap, c.Input, cpsat.Options{Workers: *workers})
		var u *cpsat.Unsupported
		if errors.As(err, &u) {
			unsupported[u.Kind]++
			continue
		}
		if err != nil {
			t.Fatalf("seed %d cpsat: %v\n%s", seed, err, describe(c))
		}
		compared++
		wall += got.Stats.Wall
		maxVars = max(maxVars, got.Stats.Vars)
		peakRSS = max(peakRSS, got.Stats.PeakRSS)
		if got.Total != want.Total {
			t.Fatalf("seed %d: price %d, oracle %d\n%s", seed, got.Total, want.Total, describe(c))
		}
		if !got.WinnerProven {
			continue
		}
		winners++
		if g, w := winner(got), oracleWinner(want); g != w {
			t.Fatalf("seed %d winner:\n got  %s\n want %s\n%s", seed, g, w, describe(c))
		}
	}
	kinds := make([]string, 0, len(unsupported))
	total := 0
	for k, v := range unsupported {
		kinds = append(kinds, fmt.Sprintf("%s %d", k, v))
		total += v
	}
	slices.Sort(kinds)
	t.Logf("carts %d (oracle too large %d); supported %d, price proven and equal %d, winner proven and equal %d", n+nsep, tooLarge, compared, compared, winners)
	t.Logf("unsupported %d: %s", total, strings.Join(kinds, "; "))
	if compared > 0 {
		t.Logf("workers %d; mean wall per cart %v (incl. tie-break solves); max vars %d; child peak RSS %d MiB", *workers, wall/time.Duration(compared), maxVars, peakRSS>>20)
	}
}

func winner(r *cpsat.Result) string {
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
