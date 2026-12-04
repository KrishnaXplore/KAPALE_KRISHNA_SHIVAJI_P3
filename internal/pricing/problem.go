package pricing

import (
	"fmt"
	"time"

	rules "p3/internal/legacy/rules6"
)

// ruleInfo is a rule that passed context filtering, with the cart lines each
// of its selectors matches.
type ruleInfo struct {
	r    *rules.Rule
	rank int // position in candidate tie order; lower wins ties

	target  []int   // percent_off, amount_off: lines with a positive per-unit saving
	perUnit []int64 // by line: saving on the unit's gross price

	buy, get []int // bxgy

	comps [][]int // bundle: matching lines per component
	union []int   // bundle: lines matching any component
}

// problem is one pricing request after filtering.
type problem struct {
	lines []Line
	start []int // index of each line's first unit in unit order
	gross int64
	units int

	cands []*rules.Rule // by rank
	ns    []*ruleInfo   // non-stackable item rules, rank order
	st    []*ruleInfo   // stackable item rules (percent_off, amount_off), rank order
	ord   []*ruleInfo   // order rules, rank order

	orderOpts [][]int // every legal choice of order rules (indices into ord)

	ubStack, ubOrder int64 // safe upper bounds on stackable and order savings
}

func newProblem(in *Input) (*problem, error) {
	if in.Rules == nil {
		return nil, fmt.Errorf("%w: no rule set", ErrInvalidInput)
	}
	p := &problem{lines: in.Lines, start: make([]int, len(in.Lines))}
	items := make([]rules.Item, len(in.Lines))
	for i, l := range in.Lines {
		switch {
		case l.SKU == "":
			return nil, fmt.Errorf("%w: lines[%d]: sku is required", ErrInvalidInput, i)
		case l.Qty < 1:
			return nil, fmt.Errorf("%w: lines[%d]: qty must be >= 1", ErrInvalidInput, i)
		case l.UnitPrice < 0 || l.UnitPrice > MaxUnitPrice:
			return nil, fmt.Errorf("%w: lines[%d]: unit price must be 0..%d", ErrInvalidInput, i, MaxUnitPrice)
		}
		p.start[i] = p.units
		p.units += l.Qty
		if p.units > MaxUnits {
			return nil, fmt.Errorf("%w: more than %d units", ErrInvalidInput, MaxUnits)
		}
		p.gross += l.UnitPrice * int64(l.Qty)
		items[i] = rules.Item{SKU: l.SKU, Category: l.Category}
	}

	p.cands = in.Rules.Candidates(items)
	for rank, r := range p.cands {
		if !eligible(r, in) {
			continue
		}
		ri := &ruleInfo{r: r, rank: rank}
		switch r.Type {
		case rules.PercentOff, rules.AmountOff:
			ri.perUnit = make([]int64, len(p.lines))
			for li, l := range p.lines {
				if r.Target.Matches(l.SKU, l.Category) {
					if s := unitSaving(r, l.UnitPrice); s > 0 {
						ri.target = append(ri.target, li)
						ri.perUnit[li] = s
					}
				}
			}
			if len(ri.target) == 0 {
				continue
			}
			if r.Stackable {
				for _, li := range ri.target {
					p.ubStack += ri.perUnit[li] * int64(p.lines[li].Qty)
				}
				p.st = append(p.st, ri)
			} else {
				p.ns = append(p.ns, ri)
			}
		case rules.BuyXGetY:
			ri.buy, ri.get = p.match(r.Buy.Selector), p.match(r.Get.Selector)
			if len(ri.buy) > 0 && len(ri.get) > 0 {
				p.ns = append(p.ns, ri)
			}
		case rules.Bundle:
			seen := make([]bool, len(p.lines))
			ok := true
			for _, c := range r.Components {
				m := p.match(c.Selector)
				ok = ok && len(m) > 0
				ri.comps = append(ri.comps, m)
				for _, li := range m {
					seen[li] = true
				}
			}
			for li, s := range seen {
				if s {
					ri.union = append(ri.union, li)
				}
			}
			if ok {
				p.ns = append(p.ns, ri)
			}
		case rules.OrderThreshold, rules.NthVisit:
			p.ubOrder += orderNominal(r, p.gross)
			p.ord = append(p.ord, ri)
		}
	}
	p.orderOpts = orderOptions(p.ord)
	return p, nil
}

// eligible applies the filters that do not depend on later choices.
func eligible(r *rules.Rule, in *Input) bool {
	if !r.InWindow(in.Context.At) || !r.AvailableAt(in.Context.Branch, in.Context.Channel) {
		return false
	}
	if r.LimitDays > 0 {
		if last, ok := in.Facts.LastRedeemed[r.ID]; ok &&
			in.Context.At.Sub(last) < time.Duration(r.LimitHours())*time.Hour {
			return false
		}
	}
	if r.Type == rules.NthVisit && in.Facts.VisitsThisMonth != r.N-1 {
		return false
	}
	return true
}

// orderOptions lists the legal order-rule choices: none, any one
// non-stackable rule alone, or any non-empty set of stackable rules.
// Indices in each option ascend, so discounts apply in tie order.
func orderOptions(ord []*ruleInfo) [][]int {
	opts := [][]int{nil}
	var stack []int
	for i, ri := range ord {
		if ri.r.Stackable {
			stack = append(stack, i)
		} else {
			opts = append(opts, []int{i})
		}
	}
	for mask := 1; mask < 1<<len(stack); mask++ {
		var o []int
		for k, i := range stack {
			if mask&(1<<k) != 0 {
				o = append(o, i)
			}
		}
		opts = append(opts, o)
	}
	return opts
}

func (p *problem) match(s rules.Selector) []int {
	var out []int
	for li, l := range p.lines {
		if s.Matches(l.SKU, l.Category) {
			out = append(out, li)
		}
	}
	return out
}

// unitSaving is a percent_off / amount_off saving on one unit, capped by what
// the unit still costs.
func unitSaving(r *rules.Rule, remaining int64) int64 {
	if r.Type == rules.PercentOff {
		return percentOf(remaining, r.PercentBP)
	}
	return min(r.Amount, remaining)
}

// orderNominal is an order rule's nominal saving on base, before capping.
func orderNominal(r *rules.Rule, base int64) int64 {
	if r.Benefit.PercentBP > 0 {
		return percentOf(base, r.Benefit.PercentBP)
	}
	return r.Benefit.Amount
}

// keyLess orders lines for "cheapest reward": price, then line order.
func (p *problem) keyLess(a, b int) bool {
	pa, pb := p.lines[a].UnitPrice, p.lines[b].UnitPrice
	if pa != pb {
		return pa < pb
	}
	return a < b
}
