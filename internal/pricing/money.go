package pricing

import (
	"math"
	"math/bits"
	"sort"
)

// mulDiv returns floor(a*b/c) for a, b >= 0 and c > 0 using a 128-bit
// intermediate, so a*b never overflows.
func mulDiv(a, b, c int64) int64 {
	if a < 0 || b < 0 || c <= 0 {
		panic("pricing: mulDiv domain")
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi >= uint64(c) {
		panic("pricing: mulDiv overflow")
	}
	q, _ := bits.Div64(hi, lo, uint64(c))
	if q > math.MaxInt64 {
		panic("pricing: mulDiv overflow")
	}
	return int64(q)
}

// percentOf returns floor(amount * bp / 10000): percentage savings round down.
func percentOf(amount, bp int64) int64 { return mulDiv(amount, bp, 10000) }

// allocate splits total across weights in proportion. Each share is floored,
// then leftover minor units go to the largest remainders, with equal
// remainders going to the later index. Shares sum to total exactly, and no
// share exceeds its weight when total <= sum(weights).
func allocate(total int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	if total == 0 {
		return out
	}
	var sum int64
	for _, w := range weights {
		sum += w
	}
	if sum <= 0 || total < 0 {
		panic("pricing: allocate domain")
	}
	rems := make([]uint64, len(weights))
	var given int64
	for i, w := range weights {
		hi, lo := bits.Mul64(uint64(total), uint64(w))
		q, r := bits.Div64(hi, lo, uint64(sum))
		out[i], rems[i] = int64(q), r
		given += int64(q)
	}
	idx := make([]int, len(weights))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		ia, ib := idx[a], idx[b]
		if rems[ia] != rems[ib] {
			return rems[ia] > rems[ib]
		}
		return ia > ib
	})
	for k := int64(0); k < total-given; k++ {
		out[idx[k]]++
	}
	return out
}
