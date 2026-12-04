// Package oracle is the exhaustive reference solver for small carts. It
// shares no search, bound or settlement code with internal/pricing: it
// enumerates every combination of rule applications, settles each with its
// own arithmetic (math/big), checks validity directly from the definitions
// in docs/ALGORITHM.md §2–5, and picks the winner with its own
// implementation of ADR 0008. From internal/rules it uses only the matcher
// and stage 1, which Phase 1 verified against an independent evaluator.
package oracle

import (
	"errors"
	"math/big"
	"sort"

	"p3/internal/rules"
)

// ErrTooLarge means the case has more combinations than MaxCombinations.
var ErrTooLarge = errors.New("oracle: too many combinations")

// MaxCombinations caps the combinations one Solve may evaluate.
var MaxCombinations = 2_000_000

// Applied is one chosen rule of the winner.
type Applied struct {
	RuleID string
	Count  int
	Slots  [][]int // units per slot, ascending; nil for order rules
}

// Result is the exhaustive answer.
type Result struct {
	Total   int64
	Applied []Applied // tie order
	// BestWith is, per eligible rule, the lowest total of any valid
	// combination containing it; absent when none exists.
	BestWith map[string]int64
	// Eligible lists the rules that passed stage 1, in tie order.
	Eligible     []string
	Combinations int // complete combinations checked
	Valid        int // of which valid
	AtOptimum    int // valid combinations with the optimal total (> 1: the tie-break decided)
}

type unit struct {
	line  int
	price int64
}

type option struct {
	k     int
	slots [][]int
}

type orule struct {
	snap  int
	r     *rules.Rule
	match [][]bool // [slot][unit]
	opts  []option
}

type solver struct {
	units  []unit
	rules  []*orule
	choice []int // option index per rule, -1 skipped
	held   []int // per unit: index of the ns rule holding it during DFS
	groups map[string]bool
	alone  bool
	nRules int
	ordAny int
	ordNS  bool
	best   *cand
	res    *Result
	err    error
}

type cand struct {
	total  int64
	chosen []int // snapshot indices, ascending
	key    []int
	pick   []int // choice per rule
}

// Solve prices the case exhaustively.
func Solve(snap *rules.Snapshot, in rules.EvalInput) (*Result, error) {
	ctx, err := rules.NewEvalContext(in)
	if err != nil {
		return nil, err
	}
	o := &solver{groups: map[string]bool{}, res: &Result{BestWith: map[string]int64{}}}
	for li, l := range in.Lines {
		for q := 0; q < l.Qty; q++ {
			o.units = append(o.units, unit{line: li, price: l.Item.UnitPrice})
		}
	}
	for _, si := range snap.Candidates(in.Lines, nil) {
		if snap.Eligible(si, &ctx) != rules.Eligible {
			continue
		}
		r := snap.Rule(si)
		o.res.Eligible = append(o.res.Eligible, r.ID)
		or := &orule{snap: si, r: r, match: make([][]bool, len(r.Pattern))}
		for j := range r.Pattern {
			or.match[j] = make([]bool, len(o.units))
			for u, un := range o.units {
				or.match[j][u] = snap.SlotMatches(si, j, &in.Lines[un.line].Item)
			}
		}
		o.options(or)
		o.rules = append(o.rules, or)
	}
	o.choice = make([]int, len(o.rules))
	o.held = make([]int, len(o.units))
	for u := range o.held {
		o.held[u] = -1
	}
	o.dfs(0)
	if o.err != nil {
		return nil, o.err
	}
	o.res.Total = o.best.total
	for i, oi := range o.best.pick {
		if oi < 0 {
			continue
		}
		r := o.rules[i]
		a := Applied{RuleID: r.r.ID, Count: 1}
		if !r.r.Benefit.Type.IsOrder() {
			a.Count, a.Slots = r.opts[oi].k, r.opts[oi].slots
		}
		o.res.Applied = append(o.res.Applied, a)
	}
	return o.res, nil
}

// options lists every assignment of units to the rule's slots with k*qty
// units per slot for one k >= 1 (repeat permitting). For an order rule the
// pattern is a presence condition: one empty option if some assignment of
// exactly qty units per slot exists, none otherwise.
func (o *solver) options(r *orule) {
	m := len(r.r.Pattern)
	isOrder := r.r.Benefit.Type.IsOrder()
	if m == 0 {
		r.opts = []option{{}}
		return
	}
	assign := make([]int, len(o.units)) // slot+1, 0 for none
	var walk func(u int)
	walk = func(u int) {
		if u == len(o.units) {
			counts := make([]int, m)
			for _, a := range assign {
				if a > 0 {
					counts[a-1]++
				}
			}
			k := counts[0] / r.r.Pattern[0].Qty
			if k == 0 {
				return
			}
			for j, s := range r.r.Pattern {
				if counts[j] != k*s.Qty {
					return
				}
			}
			if isOrder {
				if k == 1 && len(r.opts) == 0 {
					r.opts = []option{{}}
				}
				return
			}
			if rm := r.r.Policy.RepeatMax; rm > 0 && k > rm {
				return
			}
			op := option{k: k, slots: make([][]int, m)}
			for j := range op.slots {
				op.slots[j] = []int{}
			}
			for uu, a := range assign {
				if a > 0 {
					op.slots[a-1] = append(op.slots[a-1], uu)
				}
			}
			r.opts = append(r.opts, op)
			return
		}
		assign[u] = 0
		walk(u + 1)
		for j := 0; j < m; j++ {
			if r.match[j][u] {
				assign[u] = j + 1
				walk(u + 1)
			}
		}
		assign[u] = 0
	}
	walk(0)
}

func (o *solver) dfs(i int) {
	if o.err != nil {
		return
	}
	if i == len(o.rules) {
		o.res.Combinations++
		if o.res.Combinations > MaxCombinations {
			o.err = ErrTooLarge
			return
		}
		o.evaluate()
		return
	}
	o.choice[i] = -1
	o.dfs(i + 1)
	r := o.rules[i]
	p := r.r.Policy
	isOrder := r.r.Benefit.Type.IsOrder()
	switch {
	case o.alone, p.Standalone && o.nRules > 0:
		return
	case p.ExclusivityGroup != "" && o.groups[p.ExclusivityGroup]:
		return
	case isOrder && (o.ordNS || !p.Stackable && o.ordAny > 0):
		return
	}
	o.nRules++
	o.alone = p.Standalone
	if p.ExclusivityGroup != "" {
		o.groups[p.ExclusivityGroup] = true
	}
	if isOrder {
		o.ordAny++
		o.ordNS = !p.Stackable
	}
	ns := !isOrder && !p.Stackable
	for oi, op := range r.opts {
		if ns && !o.claim(i, op) {
			continue
		}
		o.choice[i] = oi
		o.dfs(i + 1)
		if ns {
			o.release(op)
		}
	}
	o.choice[i] = -1
	o.nRules--
	o.alone = false
	if p.ExclusivityGroup != "" {
		o.groups[p.ExclusivityGroup] = false
	}
	if isOrder {
		o.ordAny--
		o.ordNS = false
	}
}

func (o *solver) claim(i int, op option) bool {
	for _, s := range op.slots {
		for _, u := range s {
			if o.held[u] >= 0 {
				return false
			}
		}
	}
	for _, s := range op.slots {
		for _, u := range s {
			o.held[u] = i
		}
	}
	return true
}

func (o *solver) release(op option) {
	for _, s := range op.slots {
		for _, u := range s {
			o.held[u] = -1
		}
	}
}

// evaluate settles the current combination and keeps it if it wins.
func (o *solver) evaluate() {
	total, ok := o.settle()
	if !ok {
		return
	}
	o.res.Valid++
	c := &cand{total: total, pick: append([]int(nil), o.choice...)}
	for i, oi := range o.choice {
		if oi < 0 {
			continue
		}
		r := o.rules[i]
		c.chosen = append(c.chosen, r.snap)
		if bw, seen := o.res.BestWith[r.r.ID]; !seen || total < bw {
			o.res.BestWith[r.r.ID] = total
		}
	}
	// Assignment key: non-stackable item rules in tie order, then stackable
	// item rules in tie order; per slot the count, then the units.
	for _, stackable := range []bool{false, true} {
		for i, oi := range o.choice {
			r := o.rules[i]
			if oi < 0 || r.r.Benefit.Type.IsOrder() || r.r.Policy.Stackable != stackable {
				continue
			}
			for _, s := range r.opts[oi].slots {
				c.key = append(c.key, len(s))
				c.key = append(c.key, s...)
			}
		}
	}
	switch {
	case o.best == nil || total < o.best.total:
		o.res.AtOptimum = 1
	case total == o.best.total:
		o.res.AtOptimum++
	}
	if o.best == nil || wins(c, o.best) {
		o.best = c
	}
}

// wins implements ADR 0008: lower total; then the first rule in tie order
// where the chosen sets differ, the candidate including it; then the
// lexicographically smaller assignment key (per chosen item rule,
// non-stackable then stackable, each in tie order; per slot: unit count,
// then units ascending).
func wins(a, b *cand) bool {
	if a.total != b.total {
		return a.total < b.total
	}
	n := min(len(a.chosen), len(b.chosen))
	for i := 0; i < n; i++ {
		if a.chosen[i] != b.chosen[i] {
			return a.chosen[i] < b.chosen[i]
		}
	}
	if len(a.chosen) != len(b.chosen) {
		return len(a.chosen) > len(b.chosen)
	}
	n = min(len(a.key), len(b.key))
	for i := 0; i < n; i++ {
		if a.key[i] != b.key[i] {
			return a.key[i] < b.key[i]
		}
	}
	return len(a.key) < len(b.key)
}

// settle checks validity and computes the total, straight from the
// definitions.
func (o *solver) settle() (int64, bool) {
	n := len(o.units)
	holder := make([]int, n) // ns rule holding the unit
	for u := range holder {
		holder[u] = -1
	}
	for i, oi := range o.choice {
		r := o.rules[i]
		if oi >= 0 && !r.r.Benefit.Type.IsOrder() && !r.r.Policy.Stackable {
			for _, s := range r.opts[oi].slots {
				for _, u := range s {
					holder[u] = i
				}
			}
		}
	}
	bal := make([]int64, n)
	for u := range bal {
		bal[u] = o.units[u].price
	}
	// Non-stackable item rules: priced on gross, pick pools exclude units
	// held by other ns rules.
	for i, oi := range o.choice {
		r := o.rules[i]
		if oi < 0 || r.r.Benefit.Type.IsOrder() || r.r.Policy.Stackable {
			continue
		}
		op := r.opts[oi]
		for j, s := range r.r.Pattern {
			if s.Pick != rules.PickAny && !o.prefix(r, j, op.slots[j], func(u int) bool { return holder[u] == -1 || holder[u] == i }, o.grossKey) {
				return 0, false
			}
		}
		if !o.apply(r, op, bal) {
			return 0, false
		}
	}
	// Stackable item rules in tie order on remaining balances; pick pools
	// exclude units held by any ns rule.
	for i, oi := range o.choice {
		r := o.rules[i]
		if oi < 0 || r.r.Benefit.Type.IsOrder() || !r.r.Policy.Stackable {
			continue
		}
		op := r.opts[oi]
		key := func(u int) int64 { return bal[u] }
		for j, s := range r.r.Pattern {
			if s.Pick != rules.PickAny && !o.prefix(r, j, op.slots[j], func(u int) bool { return holder[u] == -1 }, key) {
				return 0, false
			}
		}
		if !o.apply(r, op, bal) {
			return 0, false
		}
	}
	var sub int64
	for _, b := range bal {
		sub += b
	}
	for i, oi := range o.choice {
		if rq := o.rules[i].r.Requires; oi >= 0 && rq != nil && (sub < rq.Lo || sub > rq.Hi) {
			return 0, false
		}
	}
	payable := sub
	for i, oi := range o.choice {
		r := o.rules[i]
		if oi < 0 || !r.r.Benefit.Type.IsOrder() {
			continue
		}
		var nominal int64
		if r.r.Benefit.Type == rules.OrderPercentOff {
			nominal = floorMulDiv(sub, r.r.Benefit.BasisPoint, 10000)
		} else {
			nominal = r.r.Benefit.Amount
		}
		act := min(nominal, payable)
		if act <= 0 {
			return 0, false // zero effective saving: not a chosen rule
		}
		payable -= act
	}
	return payable, true
}

func (o *solver) grossKey(u int) int64 { return o.units[u].price }

// prefix checks the pick rule: the slot's units are exactly the first |T|
// units of the pool by (key, line, position), key ascending for cheapest
// and descending for most_expensive.
func (o *solver) prefix(r *orule, j int, t []int, inPool func(int) bool, key func(int) int64) bool {
	if len(t) == 0 {
		return true
	}
	var pool []int
	for u := range o.units {
		if r.match[j][u] && inPool(u) {
			pool = append(pool, u)
		}
	}
	desc := r.r.Pattern[j].Pick == rules.PickMostExpensive
	sort.SliceStable(pool, func(a, b int) bool {
		ka, kb := key(pool[a]), key(pool[b])
		if ka != kb {
			return (ka < kb) != desc
		}
		return pool[a] < pool[b]
	})
	in := map[int]bool{}
	for _, u := range t {
		if !inPool(u) {
			return false // the slot's units must come from the pool
		}
		in[u] = true
	}
	for _, u := range pool[:len(t)] {
		if !in[u] {
			return false
		}
	}
	return true
}

// apply settles each application (units dealt to applications in order)
// on bal; every application must save something.
func (o *solver) apply(r *orule, op option, bal []int64) bool {
	b := r.r.Benefit
	for a := 0; a < op.k; a++ {
		var units []int
		for j, s := range r.r.Pattern {
			units = append(units, op.slots[j][a*s.Qty:(a+1)*s.Qty]...)
		}
		sort.Ints(units)
		if b.Type == rules.BundlePrice {
			var sum int64
			w := make([]int64, len(units))
			for i, u := range units {
				w[i] = bal[u]
				sum += bal[u]
			}
			saving := sum - b.Amount
			if saving <= 0 {
				return false
			}
			for i, share := range largestRemainder(saving, w) {
				bal[units[i]] -= share
			}
			continue
		}
		var saving int64
		bs := b.SlotIndex
		q := r.r.Pattern[bs].Qty
		for _, u := range op.slots[bs][a*q : (a+1)*q] {
			var d int64
			switch b.Type {
			case rules.PercentOff:
				d = floorMulDiv(bal[u], b.BasisPoint, 10000)
			case rules.AmountOff:
				d = min(b.Amount, bal[u])
			case rules.UnitPrice:
				d = max(0, bal[u]-b.Amount)
			}
			bal[u] -= d
			saving += d
		}
		if saving <= 0 {
			return false
		}
	}
	return true
}

func floorMulDiv(a, b, c int64) int64 {
	x := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	return x.Quo(x, big.NewInt(c)).Int64()
}

// largestRemainder splits total by weight: floors first, then one minor
// unit each to the largest remainders, equal remainders to the later index.
func largestRemainder(total int64, w []int64) []int64 {
	var sum int64
	for _, v := range w {
		sum += v
	}
	out := make([]int64, len(w))
	rem := make([]*big.Int, len(w))
	bs := big.NewInt(sum)
	var given int64
	for i, v := range w {
		q, r := new(big.Int).QuoRem(new(big.Int).Mul(big.NewInt(total), big.NewInt(v)), bs, new(big.Int))
		out[i], rem[i] = q.Int64(), r
		given += out[i]
	}
	idx := make([]int, len(w))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		if c := rem[idx[a]].Cmp(rem[idx[b]]); c != 0 {
			return c > 0
		}
		return idx[a] > idx[b]
	})
	for k := int64(0); k < total-given; k++ {
		out[idx[k]]++
	}
	return out
}
