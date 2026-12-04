package pricing

import (
	"testing"

	"pgregory.net/rapid"
)

// ordLB.lb is a lower bound on the final payable total, not an upper bound
// on order savings: for every item subtotal S in [lo, hi] and every legal
// set of order rules (one non-stackable rule alone, or stackable rules with
// at most one per exclusivity group), applied in tie order as
// min(nominal(S), payable) with percentages rounded down, the payable total
// is at least lb(lo, hi). Brute force over all subsets, independent of the
// search.
func TestOrderLowerBound(t *testing.T) {
	type rule struct {
		bp, amt   int64
		stackable bool
		group     int // -1 for none
	}
	// The worked case from review: 10% over S in [80, 100] bounds the
	// payable by 72; the real totals are 72 at S = 80 and 90 at S = 100.
	o := ordLB{nsB: []int64{1000}, nsA: []int64{0}}
	if got := o.lb(80, 100); got != 72 {
		t.Fatalf("10%% over [80, 100]: lb %d, want 72", got)
	}
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 5).Draw(t, "rules")
		rs := make([]rule, n)
		for i := range rs {
			if rapid.Bool().Draw(t, "percent") {
				rs[i].bp = rapid.Int64Range(1, 10000).Draw(t, "bp")
			} else {
				rs[i].amt = rapid.Int64Range(1, 5000).Draw(t, "amt")
			}
			rs[i].stackable = rapid.Bool().Draw(t, "stackable")
			rs[i].group = rapid.IntRange(-1, 1).Draw(t, "group")
		}
		lo := rapid.Int64Range(0, 100000).Draw(t, "lo")
		hi := lo + rapid.Int64Range(0, 100000).Draw(t, "width")
		var o ordLB
		gb, ga := map[int]int64{}, map[int]int64{}
		for _, r := range rs {
			switch {
			case !r.stackable:
				o.nsB, o.nsA = append(o.nsB, r.bp), append(o.nsA, r.amt)
			case r.group >= 0:
				o.st = true
				gb[r.group], ga[r.group] = max(gb[r.group], r.bp), max(ga[r.group], r.amt)
			default:
				o.st = true
				o.b, o.a = o.b+r.bp, o.a+r.amt
			}
		}
		for g := range gb {
			o.b, o.a = o.b+gb[g], o.a+ga[g]
		}
		bound := o.lb(lo, hi)
		for _, S := range []int64{lo, hi, lo + (hi-lo)/2, rapid.Int64Range(lo, hi).Draw(t, "S")} {
			for mask := 0; mask < 1<<n; mask++ {
				ns, groups, legal := 0, map[int]bool{}, true
				for i, r := range rs {
					if mask&(1<<i) == 0 {
						continue
					}
					if !r.stackable {
						ns++
					}
					if r.group >= 0 {
						legal = legal && !groups[r.group]
						groups[r.group] = true
					}
				}
				if !legal || ns > 1 || ns == 1 && mask&(mask-1) != 0 {
					continue
				}
				payable := S
				for i, r := range rs { // tie order = index order
					if mask&(1<<i) != 0 {
						payable -= min(percentOf(S, r.bp)+r.amt, payable)
					}
				}
				if payable < bound {
					t.Fatalf("S %d in [%d, %d], rules %+v, subset %b: payable %d below bound %d", S, lo, hi, rs, mask, payable, bound)
				}
			}
		}
	})
}
