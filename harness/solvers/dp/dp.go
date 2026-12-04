// Package dp is the memoized dynamic-programming pricing solver of the
// Phase 2 comparison (docs/phases/phase-2.md §2). It is harness-only and
// shares no search, bound or settlement code with internal/pricing; from
// internal/rules it uses only retrieval, stage 1 and the slot matcher.
//
// Recurrence. Item rules are decided one level at a time in the evaluation
// order of ALGORITHM §2: non-stackable rules in tie order (priced at gross),
// then stackable rules in tie order (on remaining balances); the order stage
// is then solved exactly at the final item subtotal S. best(level, state) is
// the canonically best completion from that state. Two completions of the
// same prefix differ only in their suffix, and ADR 0008 then compares
// (total, chosen rules of the suffix in tie order, suffix assignment key),
// so the best completion depends on the state alone and can be memoized.
//
// State: everything a later decision or the final check depends on.
//   - free: units no non-stackable rule holds (later ns rules can take
//     only these; stackable pick pools are exactly these);
//   - oblig: free units that an earlier pick slot needs some later ns rule
//     to take (§3: a pick slot's units are the first of its pool, and the
//     pool shrinks only when another rule takes a unit, so an earlier
//     slot's validity reduces to these units being taken by the end);
//   - balances of the units a stackable rule can touch;
//   - exclusivity groups taken, whether a standalone rule or any rule was
//     chosen;
//   - item savings so far and the intersection of the chosen rules'
//     requires ranges (stage 3 and the order stage depend on S).
//
// A plain remaining-unit mask would not do: it loses balances, pending pick
// obligations and the subtotal. Because savings are in the key, hits only
// occur when different prefixes reach the same state with the same saving.
//
// Unit choices. Units interchangeable for every later decision (same line,
// same balance, same holder status, same obligation status) form a class;
// a rule chooses a count per class and slot, and takes the lowest positions
// of each class, pick slots first. Among equal choices this is the one with
// the smallest assignment key, so the canonical winner is reached; the
// oracle comparison checks it.
package dp

import (
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"slices"

	"p3/internal/rules"
)

var (
	// ErrStateCap means the memo reached Options.MaxStates before the
	// winner was proven (the memory cap of the comparison).
	ErrStateCap = errors.New("dp: state cap reached")
	// ErrWorkBudget means Options.WorkBudget transitions were spent.
	ErrWorkBudget = errors.New("dp: work budget reached")
	// ErrDeadline means Options.Expired reported the deadline passed.
	ErrDeadline = errors.New("dp: deadline reached")
	// ErrUnsupported means the case is outside what this solver encodes.
	ErrUnsupported = errors.New("dp: unsupported case")
)

// Options cap the solve. Zero values mean the defaults.
type Options struct {
	MaxStates  int // memo entries; default 1,000,000
	WorkBudget int // transitions; default unlimited
	// Expired reports whether the wall-clock deadline has passed; checked
	// every 256 transitions. nil means no deadline.
	Expired func() bool
}

// Applied is one chosen rule of the winner.
type Applied struct {
	RuleID string
	Count  int
	Slots  [][]int // units per slot, ascending; nil for order rules
}

// Stats describe the solve.
type Stats struct {
	Eligible    int   // rules past stage 1
	States      int   // memoized item states
	Hits        int   // memo hits
	OrderStates int   // memoized order-stage evaluations
	Transitions int   // application vectors evaluated (including skips)
	KeyBytes    int64 // bytes of state keys stored (memory proxy)
}

// Result is the proven winner.
type Result struct {
	Total   int64
	Applied []Applied // tie order
	Stats   Stats
}

type kind int

const (
	kindNS kind = iota
	kindST
	kindOrder
)

type unit struct {
	line, pos int
	price     int64
}

type rule struct {
	snap      int
	r         *rules.Rule
	kind      kind
	match     [][]bool // [slot][unit]
	group     int      // -1 for none
	slotOrder []int    // pick slots first, then the others, each in pattern order
	present   bool     // order rules: the pattern can be filled (presence)
}

type state struct {
	free, oblig []uint64
	bal         []int64
	groups      uint64
	alone, any  bool
	saving      int64
	lo, hi      int64
}

// choice is one rule's decision: nil op means skipped.
type choice struct {
	k     int
	slots [][]int
}

// sol is a best completion: the decision at its level and the rest.
type sol struct {
	valid  bool
	total  int64
	r      *rule
	op     *choice
	next   *sol
	orders []*rule // at the order leaf: chosen order rules, tie order
}

type solver struct {
	units            []unit
	nW               int
	gross            int64
	levels           []*rule // ns then st
	nNS              int
	ord              []*rule
	stUse            []int // units some stackable slot matches (their balances are state)
	memo             map[string]*sol
	omemo            map[string]*sol
	opt              Options
	stats            Stats
	work             int
	err              error
	keyBuf           []byte
	usedBuf, slotBuf []uint64
}

// Solve prices the request exactly or returns an error. When a cap or the
// deadline stops it, the returned Result carries only the Stats so far.
func Solve(snap *rules.Snapshot, in rules.EvalInput, opt Options) (*Result, error) {
	if opt.MaxStates <= 0 {
		opt.MaxStates = 1_000_000
	}
	if opt.WorkBudget <= 0 {
		opt.WorkBudget = math.MaxInt
	}
	ctx, err := rules.NewEvalContext(in)
	if err != nil {
		return nil, err
	}
	s := &solver{opt: opt, memo: map[string]*sol{}, omemo: map[string]*sol{}}
	for li, l := range in.Lines {
		for q := 0; q < l.Qty; q++ {
			s.units = append(s.units, unit{line: li, pos: q, price: l.Item.UnitPrice})
			s.gross += l.Item.UnitPrice
		}
	}
	s.nW = (len(s.units) + 63) / 64
	s.usedBuf, s.slotBuf = make([]uint64, s.nW), make([]uint64, s.nW)
	groups := map[string]int{}
	var ns, st []*rule
	for _, si := range snap.Candidates(in.Lines, nil) {
		if snap.Eligible(si, &ctx) != rules.Eligible {
			continue
		}
		s.stats.Eligible++
		r := snap.Rule(si)
		rr := &rule{snap: si, r: r, group: -1, match: make([][]bool, len(r.Pattern))}
		for j := range r.Pattern {
			rr.match[j] = make([]bool, len(s.units))
			for u, un := range s.units {
				rr.match[j][u] = snap.SlotMatches(si, j, &in.Lines[un.line].Item)
			}
		}
		if g := r.Policy.ExclusivityGroup; g != "" {
			if _, ok := groups[g]; !ok {
				groups[g] = len(groups)
			}
			rr.group = groups[g]
		}
		for j, sl := range r.Pattern {
			if sl.Pick != rules.PickAny {
				rr.slotOrder = append(rr.slotOrder, j)
			}
		}
		for j, sl := range r.Pattern {
			if sl.Pick == rules.PickAny {
				rr.slotOrder = append(rr.slotOrder, j)
			}
		}
		switch {
		case r.Benefit.Type.IsOrder():
			rr.kind = kindOrder
			rr.present = s.presence(rr)
			s.ord = append(s.ord, rr)
		case r.Policy.Stackable:
			rr.kind = kindST
			st = append(st, rr)
		default:
			ns = append(ns, rr)
		}
	}
	if len(groups) > 64 {
		return nil, ErrUnsupported
	}
	byTie := func(a, b *rule) int { return a.snap - b.snap }
	slices.SortFunc(ns, byTie)
	slices.SortFunc(st, byTie)
	slices.SortFunc(s.ord, byTie)
	s.levels = append(ns, st...)
	s.nNS = len(ns)
	for u := range s.units {
		for _, r := range st {
			if slices.ContainsFunc(r.match, func(m []bool) bool { return m[u] }) {
				s.stUse = append(s.stUse, u)
				break
			}
		}
	}

	root := state{free: make([]uint64, s.nW), oblig: make([]uint64, s.nW), bal: make([]int64, len(s.units)), lo: math.MinInt64, hi: math.MaxInt64}
	for u, un := range s.units {
		root.free[u/64] |= 1 << (u % 64)
		root.bal[u] = un.price
	}
	best := s.solve(0, &root)
	if s.err != nil {
		return &Result{Stats: s.stats}, s.err // stats of the stopped run
	}
	if !best.valid {
		return nil, errors.New("dp: no valid candidate (the undiscounted cart is always valid)")
	}
	res := &Result{Total: best.total, Stats: s.stats}
	var applied []struct {
		snap int
		a    Applied
	}
	for x := best; x != nil; x = x.next {
		if x.op != nil {
			applied = append(applied, struct {
				snap int
				a    Applied
			}{x.r.snap, Applied{RuleID: x.r.r.ID, Count: x.op.k, Slots: x.op.slots}})
		}
		for _, o := range x.orders {
			applied = append(applied, struct {
				snap int
				a    Applied
			}{o.snap, Applied{RuleID: o.r.ID, Count: 1}})
		}
	}
	slices.SortFunc(applied, func(a, b struct {
		snap int
		a    Applied
	}) int {
		return a.snap - b.snap
	})
	for _, a := range applied {
		res.Applied = append(res.Applied, a.a)
	}
	return res, nil
}

// ---- recurrence ----------------------------------------------------------------

func (s *solver) solve(level int, st *state) *sol {
	if s.err != nil {
		return &sol{}
	}
	if level == s.nNS && !isZero(st.oblig) {
		return &sol{} // an earlier pick slot's pool still holds a unit below it
	}
	if level == len(s.levels) {
		return s.orderStage(st)
	}
	key := s.key(level, st)
	if v, ok := s.memo[key]; ok {
		s.stats.Hits++
		return v
	}
	r := s.levels[level]
	s.step()
	best := s.solve(level+1, st)
	best = &sol{valid: best.valid, total: best.total, r: r, next: best}
	if s.canInclude(r, st) {
		s.enumerate(r, st, func(op *choice, child *state) {
			s.step()
			sub := s.solve(level+1, child)
			if !sub.valid {
				return
			}
			c := &sol{valid: true, total: sub.total, r: r, op: op, next: sub}
			if !best.valid || s.better(c, best) {
				best = c
			}
		})
	}
	if s.err != nil {
		return &sol{}
	}
	s.memo[key] = best
	s.stats.States++
	s.stats.KeyBytes += int64(len(key))
	if s.stats.States > s.opt.MaxStates {
		s.err = ErrStateCap
	}
	return best
}

func (s *solver) step() {
	s.stats.Transitions++
	if s.work++; s.work > s.opt.WorkBudget {
		s.err = ErrWorkBudget
	}
	if s.opt.Expired != nil && s.work%256 == 0 && s.opt.Expired() {
		s.err = ErrDeadline
	}
}

func (s *solver) canInclude(r *rule, st *state) bool {
	switch {
	case st.alone, r.r.Policy.Standalone && st.any:
		return false
	case r.group >= 0 && st.groups&(1<<r.group) != 0:
		return false
	}
	return true
}

// key encodes the state. Balances are included only for units a stackable
// rule can touch; everything else about a unit is its free/oblig bit.
func (s *solver) key(level int, st *state) string {
	b := s.keyBuf[:0]
	b = binary.AppendUvarint(b, uint64(level))
	for _, w := range st.free {
		b = binary.LittleEndian.AppendUint64(b, w)
	}
	for _, w := range st.oblig {
		b = binary.LittleEndian.AppendUint64(b, w)
	}
	b = binary.LittleEndian.AppendUint64(b, st.groups)
	var f byte
	if st.alone {
		f |= 1
	}
	if st.any {
		f |= 2
	}
	b = append(b, f)
	b = binary.AppendVarint(b, st.saving)
	b = binary.AppendVarint(b, st.lo)
	b = binary.AppendVarint(b, st.hi)
	for _, u := range s.stUse {
		b = binary.AppendVarint(b, st.bal[u])
	}
	s.keyBuf = b
	return string(b)
}

// ---- order stage ------------------------------------------------------------------

// orderStage checks stage 3 on S and solves the order rules exactly: every
// subset legal under §2 (one non-stackable order rule alone, or stackable
// ones; groups; standalone), in tie order, each saving min(nominal(S),
// payable) > 0, best by total then chosen rules in tie order.
func (s *solver) orderStage(st *state) *sol {
	S := s.gross - st.saving
	if S < st.lo || S > st.hi {
		return &sol{}
	}
	b := binary.AppendVarint(nil, S)
	b = binary.LittleEndian.AppendUint64(b, st.groups)
	b = append(b, boolByte(st.alone), boolByte(st.any))
	key := string(b)
	if v, ok := s.omemo[key]; ok {
		return v
	}
	best := &sol{valid: true, total: S}
	var cur []*rule
	var walk func(o int, payable int64, groups uint64, alone, any, nsOrd bool, n int)
	walk = func(o int, payable int64, groups uint64, alone, any, nsOrd bool, n int) {
		if o == len(s.ord) {
			c := &sol{valid: true, total: payable, orders: slices.Clone(cur)}
			if s.betterOrders(c, best) {
				best = c
			}
			return
		}
		walk(o+1, payable, groups, alone, any, nsOrd, n)
		r := s.ord[o]
		p := r.r.Policy
		switch {
		case !r.present, alone, p.Standalone && any:
			return
		case r.group >= 0 && groups&(1<<r.group) != 0:
			return
		case nsOrd, !p.Stackable && n > 0:
			return
		case r.r.Requires != nil && !r.r.Requires.Contains(S):
			return
		}
		var nominal int64
		if r.r.Benefit.Type == rules.OrderPercentOff {
			nominal = mulDiv(S, r.r.Benefit.BasisPoint, 10000)
		} else {
			nominal = r.r.Benefit.Amount
		}
		act := min(nominal, payable)
		if act <= 0 {
			return
		}
		g := groups
		if r.group >= 0 {
			g |= 1 << r.group
		}
		cur = append(cur, r)
		walk(o+1, payable-act, g, alone || p.Standalone, true, nsOrd || !p.Stackable, n+1)
		cur = cur[:len(cur)-1]
	}
	walk(0, S, st.groups, st.alone, st.any, false, 0)
	s.omemo[key] = best
	s.stats.OrderStates++
	return best
}

// betterOrders compares two order outcomes at the same S: total, then the
// first order rule in tie order where they differ, the includer.
func (s *solver) betterOrders(a, b *sol) bool {
	if a.total != b.total {
		return a.total < b.total
	}
	return chosenBetter(snaps(a.orders), snaps(b.orders))
}

// better implements ADR 0008 on two completions of the same prefix.
func (s *solver) better(a, b *sol) bool {
	if a.total != b.total {
		return a.total < b.total
	}
	ca, cb := chosenOf(a), chosenOf(b)
	if !slices.Equal(ca, cb) {
		return chosenBetter(ca, cb)
	}
	ka, kb := keyOf(a), keyOf(b)
	return slices.Compare(ka, kb) < 0
}

func snaps(rs []*rule) []int {
	out := make([]int, len(rs))
	for i, r := range rs {
		out[i] = r.snap
	}
	return out
}

// chosenOf lists the chosen rules of a completion, ascending snapshot index.
func chosenOf(x *sol) []int {
	var out []int
	for ; x != nil; x = x.next {
		if x.op != nil {
			out = append(out, x.r.snap)
		}
		for _, o := range x.orders {
			out = append(out, o.snap)
		}
	}
	slices.Sort(out)
	return out
}

// chosenBetter: at the first rule in tie order where the sets differ, the
// one including it wins; a strict superset prefix wins.
func chosenBetter(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) > len(b)
}

// keyOf is the assignment key of a completion: chosen item rules in level
// order (ns in tie order, then st in tie order), per slot the count then
// the units.
func keyOf(x *sol) []int {
	var out []int
	for ; x != nil; x = x.next {
		if x.op == nil {
			continue
		}
		for _, sl := range x.op.slots {
			out = append(out, len(sl))
			out = append(out, sl...)
		}
	}
	return out
}

// ---- application vectors ------------------------------------------------------------

// class is a set of units interchangeable for every later decision, in
// position order.
type class struct {
	units []int
	taken int // by earlier slots of the current choice
}

// enumerate calls yield with every legal choice of rule r in state st and
// the resulting child state.
func (s *solver) enumerate(r *rule, st *state, yield func(*choice, *state)) {
	ns := r.kind == kindNS
	var classes []*class
	idx := map[[4]int64]*class{}
	for u, un := range s.units {
		free := st.free[u/64]&(1<<(u%64)) != 0
		matches := slices.ContainsFunc(r.match, func(m []bool) bool { return m[u] })
		if !matches || ns && !free {
			continue
		}
		obl := st.oblig[u/64]&(1<<(u%64)) != 0
		k := [4]int64{int64(un.line), st.bal[u], int64(boolByte(free)), int64(boolByte(obl))}
		c := idx[k]
		if c == nil {
			c = &class{}
			idx[k] = c
			classes = append(classes, c)
		}
		c.units = append(c.units, u)
	}
	m := len(r.r.Pattern)
	sumQ, kmax := 0, math.MaxInt
	for j, sl := range r.r.Pattern {
		n := 0
		for _, c := range classes {
			if r.match[j][c.units[0]] {
				n += len(c.units)
			}
		}
		kmax = min(kmax, n/sl.Qty)
		sumQ += sl.Qty
	}
	total := 0
	for _, c := range classes {
		total += len(c.units)
	}
	kmax = min(kmax, total/max(sumQ, 1))
	if rm := r.r.Policy.RepeatMax; rm > 0 {
		kmax = min(kmax, rm)
	}
	counts := make([][]int, m) // [slot][class]
	for j := range counts {
		counts[j] = make([]int, len(classes))
	}
	for k := 1; k <= kmax; k++ {
		var rec func(jj, ci, need int)
		rec = func(jj, ci, need int) {
			if s.err != nil {
				return
			}
			if need == 0 {
				if jj+1 < m {
					rec(jj+1, 0, k*r.r.Pattern[r.slotOrder[jj+1]].Qty)
					return
				}
				s.emit(r, st, k, classes, counts, yield)
				return
			}
			if ci == len(classes) {
				return
			}
			j := r.slotOrder[jj]
			c := classes[ci]
			avail := 0
			if r.match[j][c.units[0]] {
				avail = len(c.units) - c.taken
			}
			for n := min(avail, need); n >= 0; n-- {
				counts[j][ci] = n
				c.taken += n
				rec(jj, ci+1, need-n)
				c.taken -= n
			}
			counts[j][ci] = 0
		}
		rec(0, 0, k*r.r.Pattern[r.slotOrder[0]].Qty)
	}
}

// emit materialises counts (lowest positions of each class, slots in
// slotOrder), validates pick and savings, and yields the child state.
func (s *solver) emit(r *rule, st *state, k int, classes []*class, counts [][]int, yield func(*choice, *state)) {
	m := len(r.r.Pattern)
	op := &choice{k: k, slots: make([][]int, m)}
	next := make([]int, len(classes))
	for _, j := range r.slotOrder {
		for ci, n := range counts[j] {
			op.slots[j] = append(op.slots[j], classes[ci].units[next[ci]:next[ci]+n]...)
			next[ci] += n
		}
	}
	used := s.usedBuf
	clear(used)
	has := func(b []uint64, u int) bool { return b[u/64]&(1<<(u%64)) != 0 }
	for j := range op.slots {
		slices.Sort(op.slots[j])
		for _, u := range op.slots[j] {
			used[u/64] |= 1 << (u % 64)
		}
	}
	child := &state{
		free: slices.Clone(st.free), oblig: slices.Clone(st.oblig), bal: slices.Clone(st.bal),
		groups: st.groups, alone: st.alone || r.r.Policy.Standalone, any: true, saving: st.saving, lo: st.lo, hi: st.hi,
	}
	if r.group >= 0 {
		child.groups |= 1 << r.group
	}
	if rq := r.r.Requires; rq != nil {
		child.lo, child.hi = max(child.lo, rq.Lo), min(child.hi, rq.Hi)
		if child.lo > child.hi {
			return
		}
	}
	// pick validity (§3)
	for j, sl := range r.r.Pattern {
		if sl.Pick == rules.PickAny || len(op.slots[j]) == 0 {
			continue
		}
		desc := sl.Pick == rules.PickMostExpensive
		key := func(u int) int64 {
			if r.kind == kindST {
				return st.bal[u]
			}
			return s.units[u].price
		}
		before := func(u, v int) bool { // u comes before v in the pool order
			ku, kv := key(u), key(v)
			if ku != kv {
				return (ku < kv) != desc
			}
			return u < v
		}
		top := op.slots[j][0]
		for _, u := range op.slots[j][1:] {
			if before(top, u) {
				top = u
			}
		}
		inSlot := s.slotBuf
		clear(inSlot)
		for _, u := range op.slots[j] {
			inSlot[u/64] |= 1 << (u % 64)
		}
		for u := range s.units {
			if !r.match[j][u] || has(inSlot, u) {
				continue
			}
			free := st.free[u/64]&(1<<(u%64)) != 0
			if r.kind == kindST {
				if !free {
					continue // held by an ns rule: outside a stackable pool
				}
				if before(u, top) {
					return
				}
				continue
			}
			// ns pool: units no other ns rule holds = free units plus
			// this rule's own units.
			if !free && !has(used, u) {
				continue
			}
			if !before(u, top) {
				continue
			}
			if has(used, u) {
				return // this rule's own unit sits below the slot for good
			}
			child.oblig[u/64] |= 1 << (u % 64) // a later ns rule must take it
		}
		if r.kind == kindST {
			for _, u := range op.slots[j] {
				if st.free[u/64]&(1<<(u%64)) == 0 {
					return // a stackable pick slot draws from its pool only
				}
			}
		}
	}
	// settle the applications (§5): units dealt to applications in order
	b := r.r.Benefit
	for a := 0; a < k; a++ {
		var units []int
		for j, sl := range r.r.Pattern {
			units = append(units, op.slots[j][a*sl.Qty:(a+1)*sl.Qty]...)
		}
		slices.Sort(units)
		var saving int64
		if b.Type == rules.BundlePrice {
			var sum int64
			w := make([]int64, len(units))
			for i, u := range units {
				w[i] = child.bal[u]
				sum += w[i]
			}
			saving = sum - b.Amount
			if saving <= 0 {
				return
			}
			for i, share := range allocate(saving, w) {
				child.bal[units[i]] -= share
			}
		} else {
			q := r.r.Pattern[b.SlotIndex].Qty
			for _, u := range op.slots[b.SlotIndex][a*q : (a+1)*q] {
				var d int64
				switch b.Type {
				case rules.PercentOff:
					d = mulDiv(child.bal[u], b.BasisPoint, 10000)
				case rules.AmountOff:
					d = min(b.Amount, child.bal[u])
				case rules.UnitPrice:
					d = max(0, child.bal[u]-b.Amount)
				}
				child.bal[u] -= d
				saving += d
			}
			if saving <= 0 {
				return
			}
		}
		child.saving += saving
	}
	if r.kind == kindNS {
		for w := range used {
			child.free[w] &^= used[w]
			child.oblig[w] &^= used[w]
		}
	}
	yield(op, child)
}

// presence reports whether an order rule's slots can be filled with
// disjoint units (qty per slot): a bipartite matching of slot copies to
// units (Hall's condition).
func (s *solver) presence(r *rule) bool {
	var copies []int // slot index per required unit
	for j, sl := range r.r.Pattern {
		for q := 0; q < sl.Qty; q++ {
			copies = append(copies, j)
		}
	}
	owner := make([]int, len(s.units))
	for u := range owner {
		owner[u] = -1
	}
	var try func(c int, seen []bool) bool
	try = func(c int, seen []bool) bool {
		for u := range s.units {
			if !r.match[copies[c]][u] || seen[u] {
				continue
			}
			seen[u] = true
			if owner[u] < 0 || try(owner[u], seen) {
				owner[u] = c
				return true
			}
		}
		return false
	}
	for c := range copies {
		if !try(c, make([]bool, len(s.units))) {
			return false
		}
	}
	return true
}

// ---- arithmetic -----------------------------------------------------------------------

// mulDiv is floor(a*b/c) for non-negative operands, with a 128-bit
// intermediate.
func mulDiv(a, b, c int64) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	q, _ := bits.Div64(hi, lo, uint64(c))
	return int64(q)
}

// allocate splits total by weight: floors, then one minor unit each to the
// largest remainders, equal remainders to the later index.
func allocate(total int64, w []int64) []int64 {
	var sum int64
	for _, v := range w {
		sum += v
	}
	out := make([]int64, len(w))
	rem := make([]int64, len(w))
	var given int64
	for i, v := range w {
		hi, lo := bits.Mul64(uint64(total), uint64(v))
		q, r := bits.Div64(hi, lo, uint64(sum))
		out[i], rem[i] = int64(q), int64(r)
		given += out[i]
	}
	idx := make([]int, len(w))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		if rem[a] != rem[b] {
			if rem[a] > rem[b] {
				return -1
			}
			return 1
		}
		return b - a
	})
	for k := int64(0); k < total-given; k++ {
		out[idx[k]]++
	}
	return out
}

func isZero(b []uint64) bool {
	for _, w := range b {
		if w != 0 {
			return false
		}
	}
	return true
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}
