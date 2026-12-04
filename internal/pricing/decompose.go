package pricing

import (
	"math"
	"slices"
)

// opt.decompose (ALGORITHM §4, Speed-ups). When the item rules split into
// components that share no line and no exclusivity group, and nothing
// couples them through the item subtotal S, each component is searched on
// its own for its largest item saving and the winners are combined.
//
// Precondition, checked per cart (decomposable):
//   - no searched rule is standalone (a standalone rule excludes all others);
//   - no exclusivity group holds both an item rule and an order rule;
//   - every requires range is constant over the reachable S interval
//     [gross - item bound, gross]: it holds everywhere (then the rule is
//     unconditional) or nowhere (then the rule can never be chosen);
//   - the stackable order percentages, one per group, sum to at most 100%.
//
// Then the total is f(S) = S - (best order saving at S), where every order
// option saves percentOf(S, b) + a with b <= 100%, so f is non-decreasing
// and the lowest total is reached at the smallest S, that is with every
// component at its largest saving. f can be flat for a few steps (a
// percentage's floor jumps), so candidates whose S lies in the flat run
// [Smin, Smin+tmax] tie on the total; the slack pass then finds each
// component's best candidate at every saving within tmax of its best, and
// the combinations are compared under ADR 0008. That comparison
// decomposes: at the first rule in tie order (and the first assignment-key
// segment) where two combinations differ, only one component is involved,
// and each component's own winner is best there.

// greedyPass runs the greedy incumbent (ALGORITHM §4 Search, step 3).
func (s *search) greedyPass() {
	s.greedy = true
	s.nsLevel(0)
	s.greedy = false
}

// tune sets the Lagrangian prices for the bound (lagrange.go).
func (s *search) tune() {
	if s.m.err == nil && !s.noPrune {
		s.tuneLambda(s.greedyS)
	}
}

// warm runs both before a search.
func (s *search) warm() {
	s.greedyPass()
	s.tune()
}

// maxFlat bounds the flat run of f searched; a longer one (only possible
// near a zero total) falls back to the joint search.
const maxFlat = 64

type component struct {
	q       *problem
	orig    map[*cand]*cand // copy -> original
	best    candidate       // winner; total = gross - its saving
	saving  int64
	byT     []candidate // slack pass: best at saving - t
	byTok   []bool
	bestWin map[*cand]int64 // original -> best S-view of a valid candidate with it
}

// decompose reports whether it handled the search; false means the
// precondition failed and the joint search must run. On a guard error it
// returns true with s.m.err set.
func (s *search) decompose() bool {
	p := s.p
	if !s.decomposable() {
		return false
	}
	comps := s.components()
	if len(comps) < 2 {
		return false
	}
	var smin int64 = p.gross
	for _, cp := range comps {
		sub := newSearch(cp.q, s.m, s.unitClass, s.noPrune)
		sub.warm()
		if s.m.err == nil {
			sub.nsLevel(0)
		}
		s.addStats(cp.q)
		if s.m.err != nil {
			return true
		}
		cp.best, cp.saving = sub.inc, p.gross-sub.inc.total
		smin -= cp.saving
		cp.bestWin = map[*cand]int64{}
		for i, c := range sub.all {
			if bw := sub.bestWith[i]; bw != math.MaxInt64 {
				cp.bestWin[cp.orig[c]] = bw
			}
		}
	}

	// The flat run of f from smin.
	ord := s.orderAt(smin)
	if s.m.err != nil {
		return true
	}
	tmax := 0
	for smin+int64(tmax)+1 <= p.gross {
		o := s.orderAt(smin + int64(tmax) + 1)
		if s.m.err != nil {
			return true
		}
		if o.total != ord.total {
			break
		}
		if tmax++; tmax > maxFlat {
			return false
		}
	}

	// Combine.
	best := s.merge(comps, nil, ord)
	if tmax > 0 {
		for _, cp := range comps {
			sub := newSearch(cp.q, s.m, s.unitClass, s.noPrune)
			sub.slack, sub.slackBase = true, cp.best.total
			sub.byT, sub.byTok = make([]candidate, tmax+1), make([]bool, tmax+1)
			sub.inc.total = cp.best.total + int64(tmax) // prune beyond the run
			sub.nsLevel(0)
			s.addStats(cp.q)
			if s.m.err != nil {
				return true
			}
			cp.byT, cp.byTok = sub.byT, sub.byTok
			// Candidates up to tmax worse than the component's best tie
			// globally (f is flat there); the slack pass evaluates them.
			for i, c := range sub.all {
				if bw := sub.bestWith[i]; bw != math.MaxInt64 {
					if old, ok := cp.bestWin[cp.orig[c]]; !ok || bw < old {
						cp.bestWin[cp.orig[c]] = bw
					}
				}
			}
		}
		ts := make([]int, len(comps))
		var rec func(i, left int)
		rec = func(i, left int) {
			if s.m.err != nil {
				return
			}
			if i == len(comps) {
				sum := 0
				for _, t := range ts {
					sum += t
				}
				if sum == 0 {
					return // the plain combination, already in best
				}
				o := s.orderAt(smin + int64(sum))
				if s.m.err != nil {
					return
				}
				if x := s.merge(comps, ts, o); better(&x, &best) {
					best = x
				}
				return
			}
			for t := 0; t <= left; t++ {
				if comps[i].byTok[t] {
					ts[i] = t
					rec(i+1, left-t)
				}
			}
			ts[i] = 0
		}
		rec(0, tmax)
		if s.m.err != nil {
			return true
		}
	}
	s.inc = best
	p.stats.Components = len(comps)

	// Evidence for reasons: a valid component candidate with rule r and
	// S-view v, completed by the other components' winners, has item
	// subtotal v - (sum of the other savings).
	for i, c := range s.all {
		if c.kind == kindOrder {
			if bw, ok := ord.bestWith[c]; ok {
				s.bestWith[i] = bw
			}
			continue
		}
		for _, cp := range comps {
			v, ok := cp.bestWin[c]
			if !ok {
				continue
			}
			o := s.orderAt(v - (p.gross - smin - cp.saving))
			if s.m.err != nil {
				return true
			}
			s.bestWith[i] = o.total
		}
	}
	return true
}

func (s *search) addStats(q *problem) {
	st := &s.p.stats
	st.Nodes += q.stats.Nodes
	st.Leaves += q.stats.Leaves
	st.Apps += q.stats.Apps
	st.Pruned += q.stats.Pruned
	q.stats = Stats{}
}

// decomposable checks the precondition above.
func (s *search) decomposable() bool {
	p := s.p
	itemGroups := map[int]bool{}
	for _, c := range s.all {
		if c.standalone {
			return false
		}
		if c.kind != kindOrder && c.group >= 0 {
			itemGroups[c.group] = true
		}
	}
	for _, c := range p.ord {
		if c.group >= 0 && itemGroups[c.group] {
			return false
		}
	}
	s.ordParams(&s.olb)
	if s.olb.st && s.olb.b > 10000 {
		return false
	}
	lo, hi := p.gross-s.nsUB(0)-p.stCap[0], p.gross
	for _, c := range s.all {
		if r := c.r.Requires; r != nil && !outOfReach(r, lo, hi) && !(r.Contains(max(lo, 0)) && r.Contains(hi)) {
			return false
		}
	}
	return true
}

// components splits the item rules into connected components (shared line
// or exclusivity group), in tie order of their first rule, each with its
// own problem: copies of its rules with constant requires dropped and the
// order stage removed, so a leaf's total is gross minus its item saving.
// Rules whose requires never holds are left out.
func (s *search) components() []*component {
	p := s.p
	var items []*cand
	for _, c := range s.all {
		if c.kind != kindOrder && (c.r.Requires == nil || c.r.Requires.Contains(p.gross)) {
			items = append(items, c)
		}
	}
	parent := make([]int, len(items))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) {
		if ra, rb := find(a), find(b); ra != rb {
			parent[max(ra, rb)] = min(ra, rb)
		}
	}
	byLine := make([]int, len(p.lines))
	byGroup := make([]int, p.nGroup)
	for i := range byLine {
		byLine[i] = -1
	}
	for i := range byGroup {
		byGroup[i] = -1
	}
	for i, c := range items {
		for _, sl := range c.slots {
			for _, li := range sl.lines {
				if byLine[li] >= 0 {
					union(i, byLine[li])
				}
				byLine[li] = i
			}
		}
		if c.group >= 0 {
			if byGroup[c.group] >= 0 {
				union(i, byGroup[c.group])
			}
			byGroup[c.group] = i
		}
	}
	var comps []*component
	idx := map[int]*component{}
	for i, c := range items {
		r := find(i)
		cp := idx[r]
		if cp == nil {
			q := *p
			q.ns, q.st, q.ord, q.lam, q.stats = nil, nil, nil, nil, Stats{}
			cp = &component{q: &q, orig: map[*cand]*cand{}}
			idx[r] = cp
			comps = append(comps, cp)
		}
		cc := *c
		rr := *c.r
		rr.Requires = nil
		cc.r = &rr
		cc.capLines, cc.capVal, cc.unionLines, cc.lagOrder, cc.lagRed = nil, nil, nil, nil, nil
		if c.kind == kindNS {
			cc.level = len(cp.q.ns)
			cp.q.ns = append(cp.q.ns, &cc)
		} else {
			cc.level = len(cp.q.st)
			cp.q.st = append(cp.q.st, &cc)
		}
		cp.orig[&cc] = c
	}
	for _, cp := range comps {
		cp.q.bounds()
	}
	return comps
}

// orderOutcome is the order stage at a fixed item subtotal.
type orderOutcome struct {
	total    int64
	chosen   []*cand
	bestWith map[*cand]int64 // order rule -> best total of an evaluated candidate with it
}

// orderAt runs the order stage alone at item subtotal S: the canonical
// best set of order rules and the total.
func (s *search) orderAt(S int64) orderOutcome {
	p := s.p
	q := *p
	q.ns, q.st, q.lam, q.stats = nil, nil, nil, Stats{}
	sub := newSearch(&q, s.m, s.unitClass, s.noPrune)
	sub.f = p.gross - S
	sub.itemsDone()
	out := orderOutcome{total: sub.inc.total, chosen: slices.Clone(sub.inc.chosen), bestWith: map[*cand]int64{}}
	for i, c := range sub.all {
		if bw := sub.bestWith[i]; bw != math.MaxInt64 {
			out.bestWith[c] = bw
		}
	}
	return out
}

// merge builds the global candidate from each component's winner (or, with
// ts, its best at saving - ts[i]) and the order outcome.
func (s *search) merge(comps []*component, ts []int, o orderOutcome) candidate {
	seg := map[*cand][]int{}
	var chosen []*cand
	for i, cp := range comps {
		x := &cp.best
		if ts != nil && ts[i] > 0 {
			x = &cp.byT[ts[i]]
		}
		key := x.key
		for _, k := range []kind{kindNS, kindST} {
			for _, c := range x.chosen {
				if c.kind != k {
					continue
				}
				start := 0
				for range c.slots {
					start += 1 + key[start]
				}
				seg[cp.orig[c]] = key[:start]
				key = key[start:]
			}
		}
		for _, c := range x.chosen {
			chosen = append(chosen, cp.orig[c])
		}
	}
	chosen = append(chosen, o.chosen...)
	slices.SortFunc(chosen, func(a, b *cand) int { return a.snap - b.snap })
	out := candidate{total: o.total, chosen: chosen}
	for _, k := range []kind{kindNS, kindST} {
		for _, c := range chosen {
			if c.kind == k {
				out.key = append(out.key, seg[c]...)
			}
		}
	}
	return out
}
