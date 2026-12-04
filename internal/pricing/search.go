package pricing

import (
	"math"
	"slices"

	"p3/internal/rules"
)

// meter enforces the work budget and the deadline as separate guards.
type meter struct {
	budget  int
	work    int
	next    int
	expired func() bool
	phase   string
	err     error
}

// add charges n work units and reports whether a guard stopped the search.
func (m *meter) add(n int) bool {
	if m.err != nil {
		return true
	}
	m.work += n
	if m.work > m.budget {
		m.err = &BudgetError{Stop: "work", Phase: m.phase, Work: m.work}
		return true
	}
	if m.expired != nil && m.work >= m.next {
		m.next = m.work + checkEvery
		if m.expired() {
			m.err = &BudgetError{Stop: "deadline", Phase: m.phase, Work: m.work}
			return true
		}
	}
	return false
}

// run is a maximal block of units of one line with identical history: the
// same (rule, slot) placements so far, hence the same balance and pool
// positions. Under the per-unit baseline every run is one unit; under
// opt.unitclass a run splits as soon as a rule places part of it.
type run struct {
	first, n, line int
	key            int64 // gross price (ns rules) or remaining balance (st rules)
}

// decision is one item rule's choice at its level, with generation scratch.
type decision struct {
	inc    bool
	k      int
	saving int64
	slots  [][]int // units per slot, ascending; application a takes [a*qty, (a+1)*qty)
	runs   [][]run
	take   [][]int
	off    [][]int
	suffix [][]int
	taken  []int // by unit: units of a run already given to earlier slots
	// In-generation bound: the child's lower bound is base plus, per chosen
	// unit, -val (gain slots) or +val (other slots); see genBound.
	val    [][]int64
	maxSuf [][]int64 // gain slots: largest val in runs[i:]
	gain   []bool
	base   int64 // item-subtotal part of the child bound
	// Second, cap-based bound (ns rules): base2 - (savings of the chosen
	// gain units) with later rules bounded by capOf; val2 is save(u) on
	// gain slots, 0 elsewhere; acc2 the running sum for the partial choice.
	val2    [][]int64
	maxSuf2 [][]int64
	base2   int64
	acc2    int64
	hi      int64 // item subtotal before the choice: the largest reachable S
	olb     ordLB // order relaxation at this level (state is fixed during gen)
	undoU   []int
	undoV   []int64
	bset    []int // boundaries set under opt.unitclass, for undo
}

// candidate is a complete valid assignment, kept for ADR 0008 comparison.
type candidate struct {
	total  int64
	chosen []*cand // tie order
	key    []int   // per chosen item rule, per slot: count then units
}

type search struct {
	p         *problem
	m         *meter
	unitClass bool
	noPrune   bool
	greedy    bool

	held        []int  // ns level holding the unit, -1
	heldSlot    []int8 // slot within that rule
	unheld      []int  // per line: units not held by an ns rule
	boundary    []bool // unit starts a run
	bal         []int64
	mark        []int8
	f           int64 // fixed ns savings
	stSave      int64
	groupBy     []int
	nChosen     int
	alone       bool
	ordAny      int
	ordNS       bool
	s           int64
	nsDec       []decision
	stDec       []decision
	ordInc      []bool
	ordSuf      []int64
	ordGroupB   []int64 // scratch for ordParams, by group
	ordGroupA   []int64
	olb         ordLB // scratch for nsCut and stLevel
	capBuf      []int64
	lagPos      []int
	lagLeft     []int
	lagGroup    []int64
	lagGroupIdx []int
	greedyS     int64 // item savings of the greedy incumbent
	// Slack mode (decompose.go): keep the best candidate at each total
	// slackBase+t, t <= len(byT)-1, instead of one incumbent.
	slack     bool
	slackBase int64
	byT       []candidate
	byTok     []bool

	inc, cur    candidate
	stopOnRule  bool    // evidence pass: stop at the first valid leaf containing a rule
	all         []*cand // searched candidates in tie order
	bestWith    []int64 // by position in all: best valid total containing the rule
	greedyValid bool
	stats       *Stats
	appU        []int
	appW        []int64
}

func newSearch(p *problem, m *meter, unitClass, noPrune bool) *search {
	s := &search{
		p: p, m: m, unitClass: unitClass, noPrune: noPrune,
		held: make([]int, p.n), heldSlot: make([]int8, p.n), unheld: make([]int, len(p.lines)),
		boundary: make([]bool, p.n), bal: slices.Clone(p.price), mark: make([]int8, p.n),
		groupBy: make([]int, p.nGroup), nsDec: make([]decision, len(p.ns)), stDec: make([]decision, len(p.st)),
		ordInc: make([]bool, len(p.ord)), ordSuf: make([]int64, len(p.ord)+1), stats: &p.stats,
	}
	for u := range s.held {
		s.held[u] = -1
		s.boundary[u] = !unitClass
	}
	for li, l := range p.lines {
		s.unheld[li] = l.Qty
		if l.Qty > 0 {
			s.boundary[p.start[li]] = true
		}
	}
	for g := range s.groupBy {
		s.groupBy[g] = -1
	}
	s.ordGroupB = make([]int64, p.nGroup)
	s.lagGroup, s.lagGroupIdx = make([]int64, p.nGroup), make([]int, p.nGroup)
	maxSlots := 0
	for _, c := range p.ns {
		maxSlots = max(maxSlots, len(c.slots))
	}
	s.lagPos, s.lagLeft = make([]int, maxSlots), make([]int, maxSlots)
	s.ordGroupA = make([]int64, p.nGroup)
	s.all = append(append(append(s.all, p.ns...), p.st...), p.ord...)
	slices.SortFunc(s.all, func(a, b *cand) int { return a.snap - b.snap })
	s.bestWith = make([]int64, len(s.all))
	for i := range s.bestWith {
		s.bestWith[i] = math.MaxInt64
	}
	for i := range s.nsDec {
		s.nsDec[i].taken = make([]int, p.n)
	}
	for i := range s.stDec {
		s.stDec[i].taken = make([]int, p.n)
	}
	s.inc.total = p.gross // the undiscounted cart is always valid
	return s
}

// ---- compatibility (ALGORITHM §2) -------------------------------------------

func (s *search) canInclude(c *cand) bool {
	switch {
	case s.alone, c.standalone && s.nChosen > 0:
		return false
	case c.group >= 0 && s.groupBy[c.group] >= 0:
		return false
	case c.kind == kindOrder && (s.ordNS || !c.r.Policy.Stackable && s.ordAny > 0):
		return false
	}
	return true
}

func (s *search) include(c *cand) {
	s.nChosen++
	s.alone = s.alone || c.standalone
	if c.group >= 0 {
		s.groupBy[c.group] = c.snap
	}
	if c.kind == kindOrder {
		s.ordAny++
		s.ordNS = s.ordNS || !c.r.Policy.Stackable
	}
}

func (s *search) exclude(c *cand) {
	s.nChosen--
	if c.standalone {
		s.alone = false
	}
	if c.group >= 0 {
		s.groupBy[c.group] = -1
	}
	if c.kind == kindOrder {
		s.ordAny--
		if !c.r.Policy.Stackable {
			s.ordNS = false
		}
	}
}

// ---- levels ------------------------------------------------------------------

// Levels: non-stackable item rules in tie order (they consume units and are
// priced at gross), then stackable item rules in tie order (on remaining
// balances), then order rules in tie order at the final item subtotal.

func (s *search) nsLevel(d int) {
	p := s.p
	if d == len(p.ns) {
		s.transition()
		return
	}
	if s.m.add(1) {
		return
	}
	s.stats.Nodes++
	if !s.greedy && s.nsCut(d) {
		return
	}
	c, dec := p.ns[d], &s.nsDec[d]
	took := false
	if s.canInclude(c) {
		s.gen(c, dec, d, func() bool {
			took = true
			s.applyNS(c, dec, d)
			s.nsLevel(d + 1)
			s.undoNS(c, dec, d)
			return s.m.err == nil && !s.greedy
		})
	}
	if s.m.err != nil || s.greedy && took {
		return
	}
	s.nsLevel(d + 1)
}

// nsCut reports whether the subtree at ns level d is infeasible (a chosen
// rule's stage-3 range is out of reach) or cannot reach the incumbent.
func (s *search) nsCut(d int) bool {
	p := s.p
	// The bound scans every unresolved ns rule: one work unit each, so
	// work stays proportional to time on rule-dense carts.
	if s.m.add(len(p.ns) - d) {
		return true
	}
	lb, ok := s.nsLB(d)
	return !ok || s.boundCut(lb)
}

// nsLB is the lower bound on every completion at ns level d; ok is false
// when a chosen rule's stage-3 range is out of reach.
func (s *search) nsLB(d int) (lb int64, ok bool) {
	p := s.p
	ub := s.nsUB(d)
	hi := p.gross - s.f
	lo := hi - ub - p.stCap[0]
	for i := 0; i < d; i++ {
		if s.nsDec[i].inc && outOfReach(p.ns[i].r.Requires, lo, hi) {
			return 0, false
		}
	}
	s.ordParams(&s.olb)
	return s.olb.lb(lo, hi), true
}

// nsUB bounds what the ns rules at levels d.. can still save: the smallest
// of the per-unit, per-rule-cap and Lagrangian bounds.
func (s *search) nsUB(d int) int64 {
	p := s.p
	var ub int64
	for li, v := range p.sufMax[d] {
		if v > 0 {
			ub += v * int64(s.unheld[li])
		}
	}
	var caps int64
	for _, c := range p.ns[d:] {
		if s.canInclude(c) {
			caps += s.capOf(c)
		}
	}
	ub = min(ub, caps)
	if p.lam != nil {
		ub = min(ub, s.lagUB(d))
	}
	return ub
}

// capOf bounds what ns rule c can still save at gross prices on the units
// no ns rule holds: at most kmax applications fit (each slot needs qty
// unheld units of its lines, each application sumQ distinct units of the
// union, and the repeat limit), and k applications save at most their best
// units: for a bundle, the k*sumQ dearest units less k*amount (best k up
// to kmax); otherwise the kmax*qty largest per-unit savings of the benefit
// slot. Units of one line share a gross price, so the walk is by line.
func (s *search) capOf(c *cand) int64 {
	kmax := math.MaxInt
	for j := range c.slots {
		n := 0
		for _, li := range c.slots[j].lines {
			n += s.unheld[li]
		}
		kmax = min(kmax, n/c.slots[j].qty)
	}
	union := 0
	for _, li := range c.unionLines {
		union += s.unheld[li]
	}
	kmax = min(kmax, union/c.sumQ)
	if c.repeat > 0 {
		kmax = min(kmax, c.repeat)
	}
	if kmax <= 0 {
		return 0
	}
	if c.r.Benefit.Type == rules.BundlePrice {
		var best, acc int64
		k, inApp := 0, 0
		for i, li := range c.capLines {
			for n := s.unheld[li]; n > 0; n-- {
				acc += c.capVal[i]
				if inApp++; inApp == c.sumQ {
					inApp, k = 0, k+1
					acc -= c.r.Benefit.Amount
					best = max(best, acc)
					if k == kmax {
						return best
					}
				}
			}
		}
		return best
	}
	if c.capCheap {
		// The m-th dearest of any kS own units is at most the m-th dearest
		// unheld unit, so the targets (ranks kS-kt+1..kS) save at most the
		// same ranks of the unheld units.
		sq, tq := c.sumQ, c.slots[c.bslot].qty
		v := s.capBuf[:0]
		for i, li := range c.capLines {
			for n := s.unheld[li]; n > 0 && len(v) < kmax*sq; n-- {
				v = append(v, c.capVal[i])
			}
		}
		s.capBuf = v
		var best int64
		for k := 1; k <= kmax; k++ {
			var sum int64
			for _, x := range v[k*sq-k*tq : k*sq] {
				sum += x
			}
			best = max(best, sum)
		}
		return best
	}
	need := kmax * c.slots[c.bslot].qty
	var sum int64
	for i, li := range c.capLines {
		n := min(need, s.unheld[li])
		sum += int64(n) * c.capVal[i]
		if need -= n; need == 0 {
			break
		}
	}
	return sum
}

func outOfReach(r *rules.Range, lo, hi int64) bool {
	return r != nil && (hi < r.Lo || lo > r.Hi)
}

func (s *search) boundCut(lb int64) bool {
	if !s.noPrune && lb > s.inc.total {
		s.stats.Pruned++
		return true
	}
	return false
}

// ordLB is a relaxation of the order stage used by the bound: the order
// rules the current state still admits (group free, no standalone rule
// chosen), with every requires range ignored (ALGORITHM §4 Bound).
type ordLB struct {
	nsB, nsA []int64 // each admissible non-stackable order rule: bp, amount
	st       bool    // some stackable order rule is admissible
	b, a     int64   // stackable rules together: one per group (its largest
	// bp and largest amount), all ungrouped ones summed
}

func (s *search) ordParams(o *ordLB) {
	o.nsB, o.nsA = o.nsB[:0], o.nsA[:0]
	o.st, o.b, o.a = false, 0, 0
	if s.alone {
		return
	}
	gb, ga := s.ordGroupB, s.ordGroupA
	for _, c := range s.p.ord {
		if !s.canInclude(c) {
			continue
		}
		var bp, amt int64
		if c.r.Benefit.Type == rules.OrderPercentOff {
			bp = c.r.Benefit.BasisPoint
		} else {
			amt = c.r.Benefit.Amount
		}
		switch {
		case !c.r.Policy.Stackable:
			o.nsB, o.nsA = append(o.nsB, bp), append(o.nsA, amt)
		case c.group >= 0:
			o.st = true
			gb[c.group], ga[c.group] = max(gb[c.group], bp), max(ga[c.group], amt)
		default:
			o.st = true
			o.b, o.a = o.b+bp, o.a+amt
		}
	}
	for g := range gb {
		o.b, o.a = o.b+gb[g], o.a+ga[g]
		gb[g], ga[g] = 0, 0
	}
}

// lb is a lower bound on the total of every completion whose item subtotal
// S lies in [lo, hi]. The order stage either takes one non-stackable rule
// (saving at most percentOf(S, bp) + amount) or a set of stackable ones
// (at most percentOf(S, b) + a, since a sum of floors is at most the floor
// of the sum and a group yields one rule). S - percentOf(S, x) - y is
// non-decreasing in S when x <= 100% and is at least hi - percentOf(hi, x)
// - y otherwise, so evaluating at lo (or hi) bounds every S in range.
// Totals are never negative.
func (o *ordLB) lb(lo, hi int64) int64 {
	lo = max(lo, 0)
	hi = max(hi, lo)
	v := lo
	for i, bp := range o.nsB {
		v = min(v, lo-percentOf(lo, bp)-o.nsA[i])
	}
	if o.st {
		if o.b <= 10000 {
			v = min(v, lo-percentOf(lo, o.b)-o.a)
		} else {
			v = min(v, hi-percentOf(hi, o.b)-o.a)
		}
	}
	return max(v, 0)
}

// transition checks the final pick pools of the ns rules, now that every
// unit's ns holder is known, and moves to the stackable stage.
func (s *search) transition() {
	if s.enterST() {
		s.stLevel(0)
	}
}

// enterST checks every chosen ns rule's pick slots against its final pool
// and, if all hold, sets the balances the stackable stage starts from.
func (s *search) enterST() bool {
	p := s.p
	if s.m.add(len(p.ns)) {
		return false
	}
	for d, c := range p.ns {
		dec := &s.nsDec[d]
		if !dec.inc {
			continue
		}
		for j := range c.slots {
			if c.slots[j].pick != rules.PickAny && len(dec.slots[j]) > 0 && !s.nsPoolValid(c, d, j) {
				return false
			}
		}
	}
	copy(s.bal, p.price)
	for d, c := range p.ns {
		if s.nsDec[d].inc {
			s.discount(c, &s.nsDec[d], false)
		}
	}
	return true
}

func (s *search) stLevel(e int) {
	p := s.p
	if e == len(p.st) {
		s.itemsDone()
		return
	}
	if s.m.add(1) {
		return
	}
	s.stats.Nodes++
	if !s.greedy {
		lb, ok := s.stLB(e)
		if !ok || s.boundCut(lb) {
			return
		}
	}
	c, dec := p.st[e], &s.stDec[e]
	took := false
	if s.canInclude(c) {
		s.gen(c, dec, e, func() bool {
			took = true
			s.applyST(c, dec)
			s.stLevel(e + 1)
			s.undoST(c, dec)
			return s.m.err == nil && !s.greedy
		})
	}
	if s.m.err != nil || s.greedy && took {
		return
	}
	s.stLevel(e + 1)
}

// stLB is the lower bound on every completion at stackable level e; ok is
// false when a chosen rule's stage-3 range is out of reach.
func (s *search) stLB(e int) (lb int64, ok bool) {
	p := s.p
	hi := p.gross - s.f - s.stSave
	lo := hi - p.stCap[e]
	for d := range p.ns {
		if s.nsDec[d].inc && outOfReach(p.ns[d].r.Requires, lo, hi) {
			return 0, false
		}
	}
	for i := 0; i < e; i++ {
		if s.stDec[i].inc && outOfReach(p.st[i].r.Requires, lo, hi) {
			return 0, false
		}
	}
	s.ordParams(&s.olb)
	return s.olb.lb(lo, hi), true
}

// itemsDone fixes the item subtotal S, checks every chosen item rule's
// stage-3 range on it and moves to the order stage.
func (s *search) itemsDone() {
	p := s.p
	s.s = p.gross - s.f - s.stSave
	for d, c := range p.ns {
		if s.nsDec[d].inc && c.r.Requires != nil && !c.r.Requires.Contains(s.s) {
			return
		}
	}
	for e, c := range p.st {
		if s.stDec[e].inc && c.r.Requires != nil && !c.r.Requires.Contains(s.s) {
			return
		}
	}
	for o := len(p.ord) - 1; o >= 0; o-- {
		s.ordSuf[o] = s.ordSuf[o+1] + orderNominal(p.ord[o].r.Benefit, s.s)
	}
	s.ordLevel(0, s.s)
}

func (s *search) ordLevel(o int, payable int64) {
	p := s.p
	if o == len(p.ord) {
		s.leaf(payable)
		return
	}
	if s.m.add(1) {
		return
	}
	s.stats.Nodes++
	if !s.greedy && s.boundCut(payable-s.ordSuf[o]) {
		return
	}
	c := p.ord[o]
	if s.canInclude(c) && (c.r.Requires == nil || c.r.Requires.Contains(s.s)) {
		if act := min(orderNominal(c.r.Benefit, s.s), payable); act > 0 {
			s.include(c)
			s.ordInc[o] = true
			s.ordLevel(o+1, payable-act)
			s.ordInc[o] = false
			s.exclude(c)
			if s.greedy || s.m.err != nil {
				return
			}
		}
	}
	s.ordLevel(o+1, payable)
}

// ---- leaves and the deterministic winner (ADR 0008) ------------------------

func (s *search) leaf(total int64) {
	s.stats.Leaves++
	if s.greedy {
		s.greedyValid = true
		s.greedyS = s.f
	}
	for i, c := range s.all {
		if s.chosen(c) && total < s.bestWith[i] {
			s.bestWith[i] = total
			if s.stopOnRule {
				s.m.err = errEvidenceFound
				return
			}
		}
	}
	if s.slack {
		if t := total - s.slackBase; t >= 0 && t < int64(len(s.byT)) {
			s.build(&s.cur, total)
			if !s.byTok[t] || better(&s.cur, &s.byT[t]) {
				s.byT[t], s.cur = s.cur, s.byT[t]
				s.byTok[t] = true
			}
		}
		return
	}
	if total > s.inc.total {
		return
	}
	s.build(&s.cur, total)
	if total < s.inc.total || better(&s.cur, &s.inc) {
		s.inc, s.cur = s.cur, s.inc
	}
}

func (s *search) chosen(c *cand) bool {
	switch c.kind {
	case kindNS:
		return s.nsDec[c.level].inc
	case kindST:
		return s.stDec[c.level].inc
	}
	return s.ordInc[c.level]
}

func (s *search) decisionOf(c *cand) *decision {
	if c.kind == kindNS {
		return &s.nsDec[c.level]
	}
	return &s.stDec[c.level]
}

// build writes the current complete assignment into x.
func (s *search) build(x *candidate, total int64) {
	x.total = total
	x.chosen = x.chosen[:0]
	x.key = x.key[:0]
	for _, c := range s.all {
		if s.chosen(c) {
			x.chosen = append(x.chosen, c)
		}
	}
	for _, k := range []kind{kindNS, kindST} {
		for _, c := range x.chosen {
			if c.kind != k {
				continue
			}
			dec := s.decisionOf(c)
			for j := range c.slots {
				x.key = append(x.key, len(dec.slots[j]))
				x.key = append(x.key, dec.slots[j]...)
			}
		}
	}
}

// better reports whether a beats b under ADR 0008: lower total; then, at
// the first rule in tie order where the chosen sets differ, the candidate
// that includes it; then the smaller assignment key: per chosen item rule,
// non-stackable rules in tie order then stackable rules in tie order (the
// evaluation order of ALGORITHM §2), per slot the unit count then the units
// ascending, compared lexicographically.
func better(a, b *candidate) bool {
	if a.total != b.total {
		return a.total < b.total
	}
	for i := 0; i < len(a.chosen) && i < len(b.chosen); i++ {
		if a.chosen[i].snap != b.chosen[i].snap {
			return a.chosen[i].snap < b.chosen[i].snap
		}
	}
	if len(a.chosen) != len(b.chosen) {
		return len(a.chosen) > len(b.chosen)
	}
	for i := 0; i < len(a.key) && i < len(b.key); i++ {
		if a.key[i] != b.key[i] {
			return a.key[i] < b.key[i]
		}
	}
	return len(a.key) < len(b.key)
}

// ---- applying item choices ------------------------------------------------------

func (s *search) applyNS(c *cand, dec *decision, d int) {
	dec.inc = true
	for j, units := range dec.slots {
		for _, u := range units {
			s.held[u], s.heldSlot[u] = d, int8(j)
			s.unheld[s.p.uline[u]]--
		}
	}
	s.f += dec.saving
	s.include(c)
	s.split(c, dec)
}

func (s *search) undoNS(c *cand, dec *decision, d int) {
	s.unsplit(dec)
	s.exclude(c)
	s.f -= dec.saving
	for _, units := range dec.slots {
		for _, u := range units {
			s.held[u] = -1
			s.unheld[s.p.uline[u]]++
		}
	}
	dec.inc = false
}

func (s *search) applyST(c *cand, dec *decision) {
	dec.inc = true
	dec.undoU, dec.undoV = dec.undoU[:0], dec.undoV[:0]
	s.discount(c, dec, true)
	s.stSave += dec.saving
	s.include(c)
	s.split(c, dec)
}

func (s *search) undoST(c *cand, dec *decision) {
	s.unsplit(dec)
	s.exclude(c)
	s.stSave -= dec.saving
	for i := len(dec.undoU) - 1; i >= 0; i-- {
		s.bal[dec.undoU[i]] += dec.undoV[i]
	}
	dec.inc = false
}

// split marks where the chosen segments end inside runs (opt.unitclass), so
// units with different histories never share a run again. A bundle also
// splits at application boundaries: its saving is spread over each
// application's own units, so units of one slot in different applications
// can end with different balances.
func (s *search) split(c *cand, dec *decision) {
	if !s.unitClass {
		return
	}
	dec.bset = dec.bset[:0]
	set := func(u int) {
		if u < len(s.boundary) && !s.boundary[u] {
			s.boundary[u] = true
			dec.bset = append(dec.bset, u)
		}
	}
	// A slot's units in one run form one contiguous segment, so a boundary
	// after each unit whose successor is not in the same slot is exactly a
	// boundary at every segment end (the next line's first unit is always
	// a boundary already). Derived from the chosen units alone, so a
	// replayed decision (bestfirst.go) splits the same way.
	for j := range c.slots {
		units := dec.slots[j]
		for i, u := range units {
			if i+1 == len(units) || units[i+1] != u+1 {
				set(u + 1)
			}
		}
		if c.r.Benefit.Type == rules.BundlePrice {
			q := c.slots[j].qty
			for i := q; i < len(units); i += q {
				if units[i-1] == units[i]-1 {
					set(units[i])
				}
			}
		}
	}
}

func (s *search) unsplit(dec *decision) {
	for _, u := range dec.bset {
		s.boundary[u] = false
	}
	dec.bset = dec.bset[:0]
}

// discount subtracts rule c's per-unit discounts from s.bal and returns the
// saving. Bundle savings are spread over the application's units (in unit
// order) by largest remainder, weighted by their balances.
func (s *search) discount(c *cand, dec *decision, record bool) int64 {
	b := c.r.Benefit
	var total int64
	sub := func(u int, v int64) {
		s.bal[u] -= v
		total += v
		if record {
			dec.undoU = append(dec.undoU, u)
			dec.undoV = append(dec.undoV, v)
		}
	}
	for a := 0; a < dec.k; a++ {
		if b.Type == rules.BundlePrice {
			units := s.appUnits(c, dec, a)
			s.appW = s.appW[:0]
			var sum int64
			for _, u := range units {
				s.appW = append(s.appW, s.bal[u])
				sum += s.bal[u]
			}
			shares := allocate(sum-b.Amount, s.appW)
			for i, u := range units {
				sub(u, shares[i])
			}
			continue
		}
		q := c.slots[c.bslot].qty
		for _, u := range dec.slots[c.bslot][a*q : (a+1)*q] {
			sub(u, unitSaving(b, s.bal[u]))
		}
	}
	return total
}

// appUnits returns application a's units across all slots, ascending.
func (s *search) appUnits(c *cand, dec *decision, a int) []int {
	s.appU = s.appU[:0]
	for j := range c.slots {
		q := c.slots[j].qty
		s.appU = append(s.appU, dec.slots[j][a*q:(a+1)*q]...)
	}
	slices.Sort(s.appU)
	return s.appU
}

// appSavings prices each application of the choice on the current balances.
// Every application must save something (ALGORITHM §2: an application with
// zero effective saving is not made).
func (s *search) appSavings(c *cand, dec *decision) (int64, bool) {
	b := c.r.Benefit
	bal := s.bal // stackable rules: remaining balances
	if c.kind == kindNS {
		bal = s.p.price // ns rules are priced at gross
	}
	var total int64
	for a := 0; a < dec.k; a++ {
		var v int64
		if b.Type == rules.BundlePrice {
			for _, u := range s.appUnits(c, dec, a) {
				v += bal[u]
			}
			v -= b.Amount
		} else {
			q := c.slots[c.bslot].qty
			for _, u := range dec.slots[c.bslot][a*q : (a+1)*q] {
				v += unitSaving(b, bal[u])
			}
		}
		if v <= 0 {
			return 0, false
		}
		total += v
	}
	return total, true
}

// ---- pick validity (ALGORITHM §3) ---------------------------------------------

// before orders units by the pick key: value (gross price for ns rules,
// remaining balance for st rules) ascending for cheapest, descending for
// most_expensive; then (line, position), which is unit order.
func (s *search) before(c *cand, pick rules.Pick, u, v int) bool {
	vu, vv := s.p.price[u], s.p.price[v]
	if c.kind == kindST {
		vu, vv = s.bal[u], s.bal[v]
	}
	if vu != vv {
		return (vu < vv) == (pick == rules.PickCheapest)
	}
	return u < v
}

func (s *search) top(c *cand, pick rules.Pick, units []int) int {
	t := units[0]
	for _, u := range units[1:] {
		if s.before(c, pick, t, u) {
			t = u
		}
	}
	return t
}

// genValid checks a freshly generated choice against what is already
// certain: a unit in a pick slot's pool, below the slot's highest-keyed
// unit and outside the slot, breaks validity if it can never leave the
// pool. That holds for the rule's own units in other slots, for every unit
// of a stackable rule (all ns holders are known), and for a free unit no
// later ns rule can take. Greedy (strict) assumes no later consumption.
func (s *search) genValid(c *cand, dec *decision, level int) bool {
	p := s.p
	for j := range dec.slots {
		for _, u := range dec.slots[j] {
			s.mark[u] = int8(j + 1)
		}
	}
	ok := true
outer:
	for j := range c.slots {
		sl := &c.slots[j]
		if sl.pick == rules.PickAny || len(dec.slots[j]) == 0 {
			continue
		}
		t := s.top(c, sl.pick, dec.slots[j])
		if s.m.add(len(sl.lines)) {
			ok = false
			break
		}
		for _, li := range sl.lines {
			for u := p.start[li]; u < p.start[li]+p.lines[li].Qty; u++ {
				if s.mark[u] == int8(j+1) || s.held[u] >= 0 || !s.before(c, sl.pick, u, t) {
					continue
				}
				if s.mark[u] != 0 || c.kind == kindST || s.greedy || p.lastNS[li] <= level {
					ok = false
					break outer
				}
			}
		}
	}
	for j := range dec.slots {
		for _, u := range dec.slots[j] {
			s.mark[u] = 0
		}
	}
	return ok
}

// nsPoolValid checks slot j of ns rule c (level d) against its final pool:
// units matching the slot not held by another ns rule.
func (s *search) nsPoolValid(c *cand, d, j int) bool {
	p := s.p
	dec := &s.nsDec[d]
	sl := &c.slots[j]
	t := s.top(c, sl.pick, dec.slots[j])
	for _, li := range sl.lines {
		for u := p.start[li]; u < p.start[li]+p.lines[li].Qty; u++ {
			h := s.held[u]
			if h == d && int(s.heldSlot[u]) == j || h >= 0 && h != d {
				continue
			}
			if s.before(c, sl.pick, u, t) {
				return false
			}
		}
	}
	return true
}

// ---- lazy application generation ---------------------------------------------

// gen enumerates the legal choices of item rule c in the current state:
// a repeat count k and, per slot, k*qty units, taking from each run its
// lowest positions (canonical). Larger k first, and within a slot the most
// valuable runs first, so good incumbents come early. yield returns false to
// stop; gen reports false when stopped.
func (s *search) gen(c *cand, dec *decision, level int, yield func() bool) bool {
	p := s.p
	m := len(c.slots)
	if len(dec.runs) < m {
		dec.runs = make([][]run, m)
		dec.take = make([][]int, m)
		dec.off = make([][]int, m)
		dec.suffix = make([][]int, m)
		dec.slots = make([][]int, m)
	}
	union, sumQ := 0, 0
	kmax := math.MaxInt
	for j := range c.slots {
		sl := &c.slots[j]
		rs := dec.runs[j][:0]
		for _, li := range sl.lines {
			end := p.start[li] + p.lines[li].Qty
			for u := p.start[li]; u < end; {
				v := u + 1
				for v < end && !s.boundary[v] {
					v++
				}
				if s.held[u] < 0 || c.kind == kindST && sl.pick == rules.PickAny {
					key := p.price[u]
					if c.kind == kindST {
						key = s.bal[u]
					}
					rs = append(rs, run{first: u, n: v - u, line: li, key: key})
				}
				u = v
			}
		}
		s.orderRuns(c, j, rs)
		dec.runs[j] = rs
		s.genValues(c, dec, j, level)
		dec.take[j] = resize(dec.take[j], len(rs))
		dec.off[j] = resize(dec.off[j], len(rs))
		dec.suffix[j] = resize(dec.suffix[j], len(rs)+1)
		dec.suffix[j][len(rs)] = 0
		for i := len(rs) - 1; i >= 0; i-- {
			dec.suffix[j][i] = dec.suffix[j][i+1] + rs[i].n
			if s.mark[rs[i].first] == 0 {
				s.mark[rs[i].first] = 1
				union += rs[i].n
			}
		}
		kmax = min(kmax, dec.suffix[j][0]/sl.qty)
		sumQ += sl.qty
	}
	for j := range c.slots {
		for _, rn := range dec.runs[j] {
			s.mark[rn.first] = 0
		}
	}
	kmax = min(kmax, union/sumQ)
	if c.repeat > 0 {
		kmax = min(kmax, c.repeat)
	}
	base := s.genBase(c, level)
	base2 := base
	if c.kind == kindNS {
		var caps int64
		if s.m.add(len(p.ns) - level - 1) {
			return false
		}
		for _, o := range p.ns[level+1:] {
			if s.canInclude(o) {
				caps += s.capOf(o)
			}
		}
		base2 = p.gross - s.f - caps - p.stCap[0]
	}
	dec.hi = p.gross - s.f
	if c.kind == kindST {
		dec.hi -= s.stSave
	}
	s.ordParams(&dec.olb)
	for k := kmax; k >= 1; k-- {
		dec.k = k
		dec.base, dec.base2, dec.acc2 = base, base2, 0
		if c.r.Benefit.Type == rules.BundlePrice {
			dec.base += int64(k) * c.r.Benefit.Amount
			dec.base2 += int64(k) * c.r.Benefit.Amount
		}
		if !s.rec(c, dec, level, 0, 0, k*c.slots[c.slotOrder[0]].qty, 0, false, yield) {
			return false
		}
	}
	return true
}

// The in-generation bound. Including rule c with a given choice leads to a
// child whose lower bound is
//
//	lb(cur - savings(c) - UB(rest after c) - stCap, cur)
//
// For an ns rule, UB(rest) is the per-unit maximum m(u) of later ns rules
// over unheld units not used by c, so with M = sum of m over unheld units,
//
//	item LB = cur - M - stCap[0] - sum_{gain units}(save(u) - m(u)) + sum_{other units} m(u)
//
// and the child bound is lb(item LB, cur) (see ordLB.lb), monotone in the
// item LB.
//
// Gain units are the benefit slot's (each saves save(u)), or every slot of a
// bundle (save(u) = its price; the bundle subtracts k*amount, added to the
// base). For a stackable rule m = 0 and the rest is stCap[e+1]. Each chosen
// unit therefore adds a fixed amount, and the units still to choose are
// bounded by the slot's best remaining value: a safe lower bound on every
// completion, so a partial choice above the incumbent is cut (ties never).

// genBase is the part of the child bound that does not depend on the choice.
func (s *search) genBase(c *cand, level int) int64 {
	p := s.p
	if c.kind == kindST {
		cur := p.gross - s.f - s.stSave
		return cur - p.stCap[level+1]
	}
	cur := p.gross - s.f
	var m int64
	for li, v := range p.sufMax[level+1] {
		m += v * int64(s.unheld[li])
	}
	return cur - m - p.stCap[0]
}

// genValues sets the per-unit value of every run of slot j and the suffix
// maxima used by genRest.
func (s *search) genValues(c *cand, dec *decision, j, level int) {
	if len(dec.val) < len(c.slots) {
		dec.val = make([][]int64, len(c.slots))
		dec.maxSuf = make([][]int64, len(c.slots))
		dec.gain = make([]bool, len(c.slots))
		dec.val2 = make([][]int64, len(c.slots))
		dec.maxSuf2 = make([][]int64, len(c.slots))
	}
	b := c.r.Benefit
	rs := dec.runs[j]
	dec.gain[j] = j == c.bslot || b.Type == rules.BundlePrice
	val := resize64(dec.val[j], len(rs))
	for i, rn := range rs {
		var m int64
		if c.kind == kindNS {
			m = s.p.sufMax[level+1][rn.line]
		}
		switch {
		case b.Type == rules.BundlePrice:
			val[i] = rn.key - m
		case j == c.bslot:
			val[i] = unitSaving(b, rn.key) - m
		default:
			val[i] = m
		}
	}
	dec.val[j] = val
	suf := resize64(dec.maxSuf[j], len(rs)+1)
	suf[len(rs)] = math.MinInt64 / 4
	for i := len(rs) - 1; i >= 0; i-- {
		suf[i] = max(suf[i+1], val[i])
	}
	dec.maxSuf[j] = suf
	val2 := resize64(dec.val2[j], len(rs))
	for i, rn := range rs {
		switch {
		case !dec.gain[j]:
			val2[i] = 0
		case b.Type == rules.BundlePrice:
			val2[i] = rn.key
		default:
			val2[i] = unitSaving(b, rn.key)
		}
	}
	dec.val2[j] = val2
	suf2 := resize64(dec.maxSuf2[j], len(rs)+1)
	suf2[len(rs)] = math.MinInt64 / 4
	for i := len(rs) - 1; i >= 0; i-- {
		suf2[i] = max(suf2[i+1], val2[i])
	}
	dec.maxSuf2[j] = suf2
}

// genRest bounds what the units still to choose can add: for gain slots
// need times the best remaining value (subtracted), for other slots zero
// (m >= 0). Later slots need their full k*qty.
func (s *search) genRest(c *cand, dec *decision, jj, idx, need int) int64 {
	var v int64
	if j := c.slotOrder[jj]; dec.gain[j] {
		v -= int64(need) * dec.maxSuf[j][idx]
	}
	for _, j := range c.slotOrder[jj+1:] {
		if dec.gain[j] {
			v -= int64(dec.k*c.slots[j].qty) * dec.maxSuf[j][0]
		}
	}
	return v
}

// genRest2 bounds the savings the gain units still to choose can add under
// the cap-based bound.
func (s *search) genRest2(c *cand, dec *decision, jj, idx, need int) int64 {
	var v int64
	if j := c.slotOrder[jj]; dec.gain[j] {
		v += int64(need) * max(0, dec.maxSuf2[j][idx])
	}
	for _, j := range c.slotOrder[jj+1:] {
		if dec.gain[j] {
			v += int64(dec.k*c.slots[j].qty) * max(0, dec.maxSuf2[j][0])
		}
	}
	return v
}

func resize64(v []int64, n int) []int64 {
	if cap(v) < n {
		return make([]int64, n)
	}
	return v[:n]
}

func resize(v []int, n int) []int {
	if cap(v) < n {
		return make([]int, n)
	}
	v = v[:n]
	clear(v)
	return v
}

// orderRuns fixes the enumeration order of slot j's runs. Pick slots go in
// pick-key order (needed by the prefix pruning in rec); the benefit slot by
// per-unit saving; other slots most expensive first, which leaves cheap
// units for cheapest-free targets.
func (s *search) orderRuns(c *cand, j int, rs []run) {
	sl := &c.slots[j]
	b := c.r.Benefit
	slices.SortFunc(rs, func(x, y run) int {
		var vx, vy int64
		switch {
		case sl.pick == rules.PickCheapest:
			vx, vy = -x.key, -y.key
		case sl.pick == rules.PickMostExpensive:
			vx, vy = x.key, y.key
		case j == c.bslot:
			vx, vy = unitSaving(b, x.key), unitSaving(b, y.key)
		default:
			vx, vy = x.key, y.key
		}
		if vx != vy {
			if vx > vy {
				return -1
			}
			return 1
		}
		return x.first - y.first
	})
}

// rec chooses how many units slot j takes from runs[idx:], needing `need`
// more. For a pick slot the runs are in key order and the slot's units must
// form a prefix of the final pool, so once a unit that can never leave the
// pool is passed over (blocked), the slot can take nothing further.
// jj indexes c.slotOrder; j is the slot it names.
func (s *search) rec(c *cand, dec *decision, level, jj, idx, need int, acc int64, blocked bool, yield func() bool) bool {
	if need == 0 {
		if jj+1 < len(c.slots) {
			return s.rec(c, dec, level, jj+1, 0, dec.k*c.slots[c.slotOrder[jj+1]].qty, acc, false, yield)
		}
		return s.finish(c, dec, level, yield)
	}
	j := c.slotOrder[jj]
	rs := dec.runs[j]
	if idx == 0 {
		// Units still available to this slot, net of what earlier slots
		// of the rule took, so infeasible branches die at once.
		suf := dec.suffix[j]
		suf[len(rs)] = 0
		for i := len(rs) - 1; i >= 0; i-- {
			suf[i] = suf[i+1] + rs[i].n - dec.taken[rs[i].first]
		}
	}
	if idx == len(rs) || blocked || dec.suffix[j][idx] < need {
		return true
	}
	// One work unit per generation step, so the budget bounds generation
	// time as well as the number of complete vectors.
	if s.m.add(1) {
		return false
	}
	if !s.greedy && s.boundCut(dec.olb.lb(max(dec.base+acc+s.genRest(c, dec, jj, idx, need),
		dec.base2-dec.acc2-s.genRest2(c, dec, jj, idx, need)), dec.hi)) {
		return true
	}
	rn := rs[idx]
	tk := dec.taken[rn.first]
	pick := c.slots[j].pick != rules.PickAny
	if pick && tk > 0 {
		return true // this rule's own lower units of the run sit in the pool
	}
	avail := rn.n - tk
	for cnt := min(avail, need); cnt >= 0; cnt-- {
		nb := pick && avail-cnt > 0 && s.leftoverStays(c, rn, level)
		if nb && need-cnt > 0 {
			break
		}
		dec.take[j][idx], dec.off[j][idx] = cnt, tk
		dec.taken[rn.first] += cnt
		step := int64(cnt) * dec.val[j][idx]
		if dec.gain[j] {
			step = -step
		}
		step2 := int64(cnt) * dec.val2[j][idx]
		dec.acc2 += step2
		ok := s.rec(c, dec, level, jj, idx+1, need-cnt, acc+step, nb, yield)
		dec.acc2 -= step2
		dec.taken[rn.first] -= cnt
		dec.take[j][idx] = 0
		if !ok {
			return false
		}
	}
	return true
}

// leftoverStays reports whether units of rn left out of a pick slot stay in
// its pool for good: always for stackable rules and in greedy mode; for ns
// rules when no later ns rule can place a unit of that line.
func (s *search) leftoverStays(c *cand, rn run, level int) bool {
	return c.kind == kindST || s.greedy || s.p.lastNS[rn.line] <= level
}

// finish materialises the counts as unit lists, validates and prices them.
func (s *search) finish(c *cand, dec *decision, level int, yield func() bool) bool {
	for j := range c.slots {
		units := dec.slots[j][:0]
		for i, rn := range dec.runs[j] {
			for t := 0; t < dec.take[j][i]; t++ {
				units = append(units, rn.first+dec.off[j][i]+t)
			}
		}
		slices.Sort(units)
		dec.slots[j] = units
	}
	if s.m.add(1) {
		return false
	}
	s.stats.Apps++
	if !s.genValid(c, dec, level) {
		return true
	}
	saving, ok := s.appSavings(c, dec)
	if !ok {
		return true
	}
	dec.saving = saving
	return yield()
}
