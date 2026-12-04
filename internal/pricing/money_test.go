package pricing

import (
	"math"
	"math/big"
	"testing"

	"pgregory.net/rapid"
)

// mulDiv is exact floor(a*b/c) whenever the quotient fits in int64, and
// panics (never wraps) when it does not.
func TestMulDivMatchesBig(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.Int64Range(0, math.MaxInt64).Draw(t, "a")
		b := rapid.Int64Range(0, math.MaxInt64).Draw(t, "b")
		c := rapid.Int64Range(1, math.MaxInt64).Draw(t, "c")
		want := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(a), big.NewInt(b)), big.NewInt(c))
		if !want.IsInt64() {
			defer func() {
				if recover() == nil {
					t.Fatalf("mulDiv(%d,%d,%d) overflows int64 and must panic", a, b, c)
				}
			}()
			mulDiv(a, b, c)
			return
		}
		if got := mulDiv(a, b, c); got != want.Int64() {
			t.Fatalf("mulDiv(%d,%d,%d) = %d, want %s", a, b, c, got, want)
		}
	})
}

// Percentages round down and never exceed the amount, over every amount a
// cart can reach (500 units at the maximum price) and every basis point.
func TestPercentOfRoundsDown(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		amt := rapid.Int64Range(0, 10_000_000_000*MaxUnits).Draw(t, "amount")
		bp := rapid.Int64Range(0, 10000).Draw(t, "bp")
		got := percentOf(amt, bp)
		exact := new(big.Int).Mul(big.NewInt(amt), big.NewInt(bp))
		lo := new(big.Int).Mul(big.NewInt(got), big.NewInt(10000))
		hi := new(big.Int).Mul(big.NewInt(got+1), big.NewInt(10000))
		if lo.Cmp(exact) > 0 || hi.Cmp(exact) <= 0 || got > amt || got < 0 {
			t.Fatalf("percentOf(%d, %d) = %d", amt, bp, got)
		}
	})
	if got := percentOf(1, 9999); got != 0 {
		t.Fatalf("1¢ × 99.99%% = %d, want 0 (round down)", got)
	}
}

// Shares sum exactly to the total, none exceeds its weight when the total
// fits, each share is its floor or floor+1, and the worked example splits
// 1000 over three equal lines as 333/333/334 (ties to the later index).
func TestAllocate(t *testing.T) {
	if got := allocate(1000, []int64{1000, 1000, 1000}); got[0] != 333 || got[1] != 333 || got[2] != 334 {
		t.Fatalf("1000 over 3 equal lines = %v, want [333 333 334]", got)
	}
	if got := allocate(2, []int64{1, 1}); got[0] != 1 || got[1] != 1 {
		t.Fatalf("two 1¢ discounts over two 1¢ lines = %v", got)
	}
	if got := allocate(1, []int64{1, 1}); got[0] != 0 || got[1] != 1 {
		t.Fatalf("1¢ over two 1¢ lines = %v, want the later line", got)
	}
	rapid.Check(t, func(t *rapid.T) {
		w := rapid.SliceOfN(rapid.Int64Range(0, 10_000_000_000), 1, 100).Draw(t, "weights")
		var sum int64
		for _, v := range w {
			sum += v
		}
		if sum == 0 {
			return
		}
		total := rapid.Int64Range(0, sum).Draw(t, "total")
		got := allocate(total, w)
		var s int64
		for i, v := range got {
			fl := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(total), big.NewInt(w[i])), big.NewInt(sum)).Int64()
			if v < 0 || v > w[i] || v != fl && v != fl+1 {
				t.Fatalf("share %d = %d, weight %d, floor %d", i, v, w[i], fl)
			}
			s += v
		}
		if s != total {
			t.Fatalf("shares sum to %d, want %d", s, total)
		}
	})
}
