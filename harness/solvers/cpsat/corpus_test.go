package cpsat_test

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/harness/solvers/cpsat"
	"p3/internal/pricing"
	"p3/internal/rules"
)

var corpusCarts = flag.Int("cpsat.corpus", 8, "carts per corpus and size in TestMatchesProduction")

// The oracle cannot reach corpus-sized carts; there CP-SAT is checked
// against the production search (itself oracle-verified) wherever both
// prove a result. The corpora exercise what the small-cart generator does
// not: meal-deal pairs, stackable amount-off rules on discounted units,
// cheapest-free pick slots and loyalty order rules. Smaller line counts
// let both prove most carts.
func TestMatchesProduction(t *testing.T) {
	s, err := cpsat.Start(python(t), "model.py")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := *corpusCarts
	if testing.Short() {
		n = 4
	}
	for _, base := range []generator.PricingSpec{generator.PricingRepresentative, generator.PricingDense, generator.PricingAdversarial} {
		for _, lines := range []int{4, 8, 12} {
			spec := base
			spec.Lines = lines
			snap, err := rules.Compile(generator.PricingVersion(spec))
			if err != nil {
				t.Fatal(err)
			}
			both, cpOnly, prodOnly, neither := 0, 0, 0, 0
			for seed := uint64(0); seed < uint64(n); seed++ {
				in := generator.PricingInput(spec, seed)
				want, perr := pricing.Price(pricing.Request{Rules: snap, Input: in}, pricing.Options{WorkBudget: 1 << 24})
				got, cerr := s.Solve(snap, in, cpsat.Options{Workers: *workers, TimeLimit: 5 * time.Second})
				var u *cpsat.Unsupported
				if errors.As(cerr, &u) {
					t.Fatalf("%s lines %d seed %d: corpus case unsupported: %v", spec.Name, lines, seed, cerr)
				}
				cpOK := cerr == nil && got.WinnerProven
				switch {
				case perr == nil && cpOK:
					both++
				case cpOK:
					cpOnly++
					continue
				case perr == nil:
					prodOnly++
					if cerr == nil && got.PriceProven && got.Total != want.Total {
						t.Fatalf("%s lines %d seed %d: price %d, production %d", spec.Name, lines, seed, got.Total, want.Total)
					}
					continue
				default:
					neither++
					continue
				}
				if g, w := winner(got), prodWinner(want); got.Total != want.Total || g != w {
					t.Fatalf("%s lines %d seed %d:\n cpsat %d %s\n prod  %d %s", spec.Name, lines, seed, got.Total, g, want.Total, w)
				}
			}
			t.Logf("%-14s lines %2d: both proved and equal %d, only cp-sat %d, only production %d, neither %d", spec.Name, lines, both, cpOnly, prodOnly, neither)
		}
	}
}

func prodWinner(r *pricing.Result) string {
	var b strings.Builder
	for _, a := range r.Applied {
		fmt.Fprintf(&b, "%s×%d%v ", a.RuleID, a.Count, a.Slots)
	}
	return b.String()
}
