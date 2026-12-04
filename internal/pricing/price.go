package pricing

import (
	"fmt"
	"math"
	"slices"
)

// Price returns the proven lowest valid total and its canonical winner, or
// an error: ErrInvalidInput, ErrCartTooLarge, or a *BudgetError wrapping
// ErrSearchBudget when a guard stops the search before the winner is proven.
// The same request and options always give the same result.
func Price(req Request, opt Options) (*Result, error) {
	s, err := prepare(req, opt)
	if err != nil {
		return nil, err
	}
	s.m.phase = "search"
	if opt.version() < SearchV3Decompose || !s.decompose() {
		s.tune()
		if s.m.err == nil {
			s.nsLevel(0)
		}
	}
	if s.m.err != nil {
		return nil, s.m.err
	}
	return s.result(opt)
}

// Greedy returns the greedy incumbent alone: rules in level order, each
// taking its first legal choice, no backtracking. It is not exact; the
// solver comparison measures how often it misses and by how much.
func Greedy(req Request, opt Options) (*Result, error) {
	s, err := prepare(req, opt)
	if err != nil {
		return nil, err
	}
	return s.result(opt)
}

// prepare runs retrieval, stage 1 and the greedy incumbent.
func prepare(req Request, opt Options) (*search, error) {
	v := opt.version()
	if v < SearchV1PerUnit || v > SearchV3Decompose {
		return nil, fmt.Errorf("%w: unknown search version %d", ErrInvalidInput, v)
	}
	budget := opt.WorkBudget
	if budget <= 0 {
		budget = DefaultWorkBudget
	}
	m := &meter{budget: budget, expired: opt.Expired, phase: "prepare"} // next = 0: the first unit checks the deadline
	p, err := newProblem(&req, m)
	if err != nil {
		return nil, err
	}
	s := newSearch(p, m, v >= SearchV2UnitClass, opt.NoPrune)
	s.greedyPass()
	if m.err != nil {
		return nil, m.err
	}
	p.stats.GreedyTotal, p.stats.GreedyValid = s.inc.total, s.greedyValid
	return s, nil
}

// evidence looks for one valid candidate that contains rule c, using c
// alone, within evidenceBudget work units. The winner is optimal, pruning
// is strict and equal-total candidates are never pruned (so a candidate
// with c at the winner's total would have been evaluated and given
// tie_break). Therefore, if any valid candidate with c exists, every one
// costs more than the winner: worse_total is established.
func (s *search) evidence(c *cand) bool {
	p := *s.p
	cc := *c
	cc.level = 0
	p.ns, p.st, p.ord = nil, nil, nil
	switch c.kind {
	case kindNS:
		p.ns = []*cand{&cc}
	case kindST:
		p.st = []*cand{&cc}
	default:
		p.ord = []*cand{&cc}
	}
	p.bounds()
	sub := newSearch(&p, &meter{budget: evidenceBudget, phase: "evidence"}, s.unitClass, true)
	sub.stopOnRule = true
	sub.nsLevel(0)
	return sub.bestWith[0] != math.MaxInt64
}

// result settles the winner from scratch (independently of the search
// state) and reports it with the rejection reasons. A settled total that
// differs from the search's winning total is an ErrMoney invariant error.
func (s *search) result(opt Options) (*Result, error) {
	p := s.p
	w := &s.inc
	res := &Result{Gross: p.gross, SearchVersion: opt.version(), WorkBudget: s.m.budget}
	res.Units = make([]Unit, p.n)
	for u := range res.Units {
		li := p.uline[u]
		res.Units[u] = Unit{Line: li, Pos: u - p.start[li], Price: p.price[u]}
	}

	// Decode the chosen item rules' slots from the assignment key.
	type item struct {
		c   *cand
		dec decision
	}
	var items []item
	key := w.key
	for _, k := range []kind{kindNS, kindST} {
		for _, c := range w.chosen {
			if c.kind != k {
				continue
			}
			it := item{c: c, dec: decision{slots: make([][]int, len(c.slots))}}
			for j := range c.slots {
				n := key[0]
				it.dec.slots[j] = slices.Clone(key[1 : 1+n])
				key = key[1+n:]
			}
			it.dec.k = len(it.dec.slots[0]) / c.slots[0].qty
			items = append(items, it)
		}
	}

	// Settle in evaluation order: ns rules on gross, stackable rules in tie
	// order on remaining balances, then order rules in tie order on S.
	// Item rules record each unit's discount (the undo log), which becomes
	// the unit's allocation for that rule.
	copy(s.bal, p.price)
	saving := make(map[*cand]int64, len(w.chosen))
	for _, st := range []bool{false, true} {
		for i := range items {
			if (items[i].c.kind == kindST) == st {
				it := &items[i]
				v := s.discount(it.c, &it.dec, true)
				for k, u := range it.dec.undoU {
					res.Units[u].addDiscount(it.c.id, it.dec.undoV[k])
				}
				saving[it.c] = v
				res.ItemSavings += v
			}
		}
	}
	for u := range res.Units {
		res.Units[u].ItemDiscount = p.price[u] - s.bal[u]
	}
	res.ItemSubtotal = p.gross - res.ItemSavings
	payable := res.ItemSubtotal
	for _, c := range w.chosen {
		if c.kind == kindOrder {
			v := min(orderNominal(c.r.Benefit, res.ItemSubtotal), payable)
			saving[c] = v
			payable -= v
			res.OrderSavings += v
			s.allocateOrder(res, c.id, v)
		}
	}
	res.Total = payable
	if res.Total != w.total {
		return nil, moneyErr("settled total %d differs from the search's winning total %d", res.Total, w.total)
	}
	for u := range res.Units {
		x := &res.Units[u]
		x.Paid = x.Price - x.ItemDiscount - x.OrderDiscount
	}

	dec := map[*cand]*decision{}
	for i := range items {
		dec[items[i].c] = &items[i].dec
	}
	for _, c := range w.chosen {
		a := AppliedRule{RuleID: c.id, Benefit: c.r.Benefit.Type, Stackable: c.r.Policy.Stackable, Count: 1, Saving: saving[c]}
		if d := dec[c]; d != nil {
			a.Count, a.Slots = d.k, d.slots
			for j, units := range d.slots {
				for i, u := range units {
					res.Units[u].Roles = append(res.Units[u].Roles, UnitRole{RuleID: c.id, Slot: j, Role: c.slots[j].role, App: i / c.slots[j].qty})
				}
			}
		}
		res.Applied = append(res.Applied, a)
	}

	// Reasons. A rule outside the winner gets tie_break if an evaluated
	// valid candidate containing it had the winner's total, worse_total if
	// one existed and all cost more (pruning is strict, so every pruned
	// candidate costs more than the winner), else not_selected.
	rej := slices.Clone(p.rej)
	in := map[*cand]bool{}
	for _, c := range w.chosen {
		in[c] = true
	}
	for i, c := range s.all {
		if in[c] {
			continue
		}
		reason := ReasonNotSelected
		switch bw := s.bestWith[i]; {
		case bw == w.total:
			reason = ReasonTieBreak
		case bw != math.MaxInt64 || s.evidence(c):
			reason = ReasonWorseTotal
		}
		rej = append(rej, rejection{c.snap, c.id, reason})
	}
	slices.SortFunc(rej, func(a, b rejection) int { return a.snap - b.snap })
	for _, r := range rej {
		res.Rejected = append(res.Rejected, Rejection{RuleID: r.id, Reason: r.reason})
	}
	p.stats.Work = s.m.work
	res.Stats = p.stats
	return res, nil
}
