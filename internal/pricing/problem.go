package pricing

import (
	"fmt"
	"math"
	"slices"

	"p3/internal/rules"
)

// kind is how a rule takes part in the search.
type kind uint8

const (
	kindNS    kind = iota // non-stackable item rule: consumes units
	kindST                // stackable item rule: applies on remaining balances
	kindOrder             // order rule: discounts the item subtotal
)

type slotInfo struct {
	qty   int
	role  rules.Role
	pick  rules.Pick
	lines []int  // matching lines, ascending
	match []bool // by line

}

// cand is a stage-1-eligible rule with at least one possible application.
type cand struct {
	snap       int // snapshot index = tie-order rank
	id         string
	r          *rules.Rule
	kind       kind
	slots      []slotInfo
	bslot      int // benefit slot for percent/amount/unit_price, else -1
	group      int // exclusivity group, -1 for none
	standalone bool
	repeat     int // applications allowed; 0 means unlimited
	level      int // index within its level list (ns, st or ord)
	// slotOrder is the order in which generation fills slots: pick slots
	// first, then the others, each in pattern order. Within a run of
	// identical units a pick slot must hold the lower positions (the pick
	// key breaks equal prices by position), so this order makes "lowest
	// positions first" canonical.
	slotOrder []int
	// Dynamic cap (search.capOf): sumQ units per application; capLines are
	// the lines of a bundle's slots by price descending, or the benefit
	// slot's lines by per-unit saving descending, with capVal that value.
	sumQ       int
	capLines   []int
	capVal     []int64
	unionLines []int // lines matching any slot
	// capCheap: the benefit slot is pick: cheapest and every slot's lines
	// lie within it, so (ALGORITHM §3) the targets are the cheapest k*qty
	// of the rule's own k*sumQ units.
	capCheap bool
	// Lagrangian bound (lagrange.go): per slot, lines by reduced gain.
	lagOrder [][]int
	lagRed   [][]int64
}

type rejection struct {
	snap   int
	id     string
	reason string
}

// problem is one request after stage 1, with its precomputed bounds.
type problem struct {
	snap   *rules.Snapshot
	lines  []rules.Line
	start  []int   // first unit of each line
	uline  []int   // line of each unit
	price  []int64 // gross price of each unit
	n      int     // units
	gross  int64
	ns     []*cand
	st     []*cand
	ord    []*cand
	nGroup int
	lam    []int64 // Lagrangian unit price per line; nil until tuned
	rej    []rejection
	stats  Stats

	sufMax [][]int64 // [ns level][line]: largest per-unit saving any ns rule at or after the level can give
	lastNS []int     // per line: last ns level that can place a unit of the line, -1 if none
	stCap  []int64   // [st level]: sum of the gross saving caps of st rules at or after the level
}

// validateCart enforces the cart limits and value ranges.
func validateCart(lines []rules.Line) error {
	if len(lines) > MaxLines {
		return fmt.Errorf("%w: %d lines; limit %d", ErrCartTooLarge, len(lines), MaxLines)
	}
	units := 0
	for i, l := range lines {
		switch {
		case l.Qty < 1:
			return fmt.Errorf("%w: lines[%d]: qty must be at least 1", ErrInvalidInput, i)
		case l.Qty > MaxQtyPerLine:
			return fmt.Errorf("%w: lines[%d]: qty %d; limit %d", ErrCartTooLarge, i, l.Qty, MaxQtyPerLine)
		case l.Item.UnitPrice < 0 || l.Item.UnitPrice > rules.MaxMoney:
			return fmt.Errorf("%w: lines[%d]: unit price must be 0..%d", ErrInvalidInput, i, rules.MaxMoney)
		}
		units += l.Qty
	}
	if units > MaxUnits {
		return fmt.Errorf("%w: %d units; limit %d", ErrCartTooLarge, units, MaxUnits)
	}
	return nil
}

// newProblem runs retrieval and stage 1 and builds the search problem. It
// charges work for retrieval and eligibility nodes (ALGORITHM §4, Limits).
func newProblem(req *Request, w *meter) (*problem, error) {
	if req.Rules == nil {
		return nil, fmt.Errorf("%w: no rule version", ErrInvalidInput)
	}
	lines := req.Input.Lines
	if err := validateCart(lines); err != nil {
		return nil, err
	}
	ctx, err := rules.NewEvalContext(req.Input)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	p := &problem{snap: req.Rules, lines: lines, start: make([]int, len(lines))}
	for i, l := range lines {
		p.start[i] = p.n
		p.n += l.Qty
		p.gross += l.Item.UnitPrice * int64(l.Qty)
	}
	p.uline = make([]int, p.n)
	p.price = make([]int64, p.n)
	for i, l := range lines {
		for u := p.start[i]; u < p.start[i]+l.Qty; u++ {
			p.uline[u], p.price[u] = i, l.Item.UnitPrice
		}
	}

	retrieved := req.Rules.Candidates(lines, nil)
	p.stats.Retrieved = len(retrieved)
	if w.add(len(retrieved)) {
		return nil, w.err
	}
	var groups []string // interned in first-seen tie order; only identity matters
	for _, si := range retrieved {
		r := req.Rules.Rule(si)
		if w.add(1 + req.Rules.EligibilityNodes(si)) {
			return nil, w.err
		}
		if reason := req.Rules.Eligible(si, &ctx); reason != rules.Eligible {
			p.rej = append(p.rej, rejection{si, r.ID, reason.String()})
			continue
		}
		p.stats.Eligible++
		c := &cand{snap: si, id: r.ID, r: r, bslot: -1, group: -1, standalone: r.Policy.Standalone, repeat: r.Policy.RepeatMax}
		switch {
		case r.Benefit.Type.IsOrder():
			c.kind = kindOrder
		case r.Policy.Stackable:
			c.kind = kindST
		default:
			c.kind = kindNS
		}
		if t := r.Benefit.Type; t == rules.PercentOff || t == rules.AmountOff || t == rules.UnitPrice {
			c.bslot = r.Benefit.SlotIndex
		}
		c.slots = make([]slotInfo, len(r.Pattern))
		for j, s := range r.Pattern {
			si2 := slotInfo{qty: s.Qty, role: s.Role, pick: s.Pick, match: make([]bool, len(lines))}
			for li := range lines {
				if req.Rules.SlotMatches(si, j, &lines[li].Item) {
					si2.match[li] = true
					si2.lines = append(si2.lines, li)
				}
			}
			c.slots[j] = si2
		}
		for _, pickFirst := range []bool{true, false} {
			for j, s := range r.Pattern {
				if (s.Pick != rules.PickAny) == pickFirst {
					c.slotOrder = append(c.slotOrder, j)
				}
			}
		}
		if !p.possible(c) {
			p.rej = append(p.rej, rejection{si, r.ID, ReasonNoMatchingUnits})
			continue
		}
		if g := r.Policy.ExclusivityGroup; g != "" {
			c.group = -1
			for gi, name := range groups {
				if name == g {
					c.group = gi
				}
			}
			if c.group < 0 {
				c.group = len(groups)
				groups = append(groups, g)
			}
		}
		switch c.kind {
		case kindNS:
			c.level = len(p.ns)
			p.ns = append(p.ns, c)
		case kindST:
			c.level = len(p.st)
			p.st = append(p.st, c)
		default:
			c.level = len(p.ord)
			p.ord = append(p.ord, c)
		}
	}
	p.nGroup = len(groups)
	p.stats.Searched = len(p.ns) + len(p.st) + len(p.ord)
	p.bounds()
	return p, nil
}

// possible reports whether rule c could have a positive-saving application
// on this cart, ignoring every other rule and the pick constraint. It is a
// necessary condition only, so a false answer is proof for
// no_matching_units. Slot feasibility is Hall's condition over every subset
// of slots (at most 4 slots, so at most 15 subsets).
func (p *problem) possible(c *cand) bool {
	m := len(c.slots)
	for mask := 1; mask < 1<<m; mask++ {
		need, have := 0, 0
		for li := range p.lines {
			for j := 0; j < m; j++ {
				if mask&(1<<j) != 0 && c.slots[j].match[li] {
					have += p.lines[li].Qty
					break
				}
			}
		}
		for j := 0; j < m; j++ {
			if mask&(1<<j) != 0 {
				need += c.slots[j].qty
			}
		}
		if have < need {
			return false
		}
	}
	b := c.r.Benefit
	switch b.Type {
	case rules.OrderPercentOff:
		return percentOf(p.gross, b.BasisPoint) > 0
	case rules.OrderAmountOff:
		return b.Amount > 0 && p.gross > 0
	case rules.BundlePrice:
		// The most an application can cost at gross is the sum of the
		// application's most expensive matching units.
		size := 0
		for _, s := range c.slots {
			size += s.qty
		}
		var prices []int64
		for li := range p.lines {
			for _, s := range c.slots {
				if s.match[li] {
					for q := 0; q < p.lines[li].Qty; q++ {
						prices = append(prices, p.lines[li].Item.UnitPrice)
					}
					break
				}
			}
		}
		sortDesc(prices)
		var sum int64
		for i := 0; i < size && i < len(prices); i++ {
			sum += prices[i]
		}
		return sum > b.Amount
	default:
		for _, li := range c.slots[c.bslot].lines {
			if unitSaving(b, p.lines[li].Item.UnitPrice) > 0 {
				return true
			}
		}
		return false
	}
}

// unitSaving is the saving of a per-unit item benefit on one balance.
func unitSaving(b rules.Benefit, bal int64) int64 {
	switch b.Type {
	case rules.PercentOff:
		return percentOf(bal, b.BasisPoint)
	case rules.AmountOff:
		return min(b.Amount, bal)
	case rules.UnitPrice:
		return max(0, bal-b.Amount)
	}
	return 0
}

// bounds precomputes the safe upper bounds of ALGORITHM §4 (Bound).
func (p *problem) bounds() {
	nl := len(p.lines)
	// Per line, the most any one ns rule can take off one unit, under an
	// attribution of each application's saving to its units: any split
	// where every application's saving is at most the sum of its units'
	// values bounds every completion, because ns applications use disjoint
	// units. Each rule uses the attribution with the smallest total over
	// the cart (attribute).
	p.sufMax = make([][]int64, len(p.ns)+1)
	p.sufMax[len(p.ns)] = make([]int64, nl)
	p.lastNS = make([]int, nl)
	for li := range p.lastNS {
		p.lastNS[li] = -1
	}
	choice := p.chooseAttributions()
	for d := len(p.ns) - 1; d >= 0; d-- {
		c := p.ns[d]
		row := append([]int64(nil), p.sufMax[d+1]...)
		vals := choice[d]
		for li := 0; li < nl; li++ {
			row[li] = max(row[li], vals[li])
			if p.lastNS[li] < 0 {
				for _, s := range c.slots {
					if s.match[li] {
						p.lastNS[li] = d
					}
				}
			}
		}
		p.sufMax[d] = row
	}
	// Stackable caps at gross: balances never exceed gross prices.
	p.stCap = make([]int64, len(p.st)+1)
	for e := len(p.st) - 1; e >= 0; e-- {
		p.stCap[e] = p.stCap[e+1] + p.stackCap(p.st[e])
	}
	for _, c := range p.ns {
		p.capPrep(c)
	}
}

// gain is what one unit of line li in slot j adds to an application's
// saving at gross: its price in a bundle, its per-unit saving in the
// benefit slot, nothing in a qualifier or other slot.
func (p *problem) gain(c *cand, j, li int) int64 {
	price := p.lines[li].Item.UnitPrice
	switch {
	case c.r.Benefit.Type == rules.BundlePrice:
		return price
	case j == c.bslot:
		return unitSaving(c.r.Benefit, price)
	}
	return 0
}

// attribute returns per-line unit values for ns rule c such that every
// application's saving is at most the sum of its units' values. Candidates:
// attribute everything to slot a (its units get their own gain plus an
// equal share, rounded up, of the most the other slots can add, less a
// bundle's amount; lines outside slot a get 0), or, for a bundle, spread
// the amount over all sumQ units. Attributing to the scarcest slot means
// the bound counts at most as many applications as that slot can fill.
func (p *problem) attribute(c *cand) [][]int64 {
	nl := len(p.lines)
	var opts [][]int64
	cur := make([]int64, nl)
	try := func() {
		opts = append(opts, append([]int64(nil), cur...))
	}
	var amount int64
	if c.r.Benefit.Type == rules.BundlePrice {
		amount = c.r.Benefit.Amount
		sumQ := int64(0)
		for _, s := range c.slots {
			sumQ += int64(s.qty)
		}
		for li := range cur {
			cur[li] = 0
			for j, s := range c.slots {
				if s.match[li] {
					cur[li] = max(cur[li], p.gain(c, j, li)-amount/sumQ)
				}
			}
			cur[li] = max(cur[li], 0)
		}
		try()
	}
	maxGain := make([]int64, len(c.slots))
	for j, s := range c.slots {
		for _, li := range s.lines {
			maxGain[j] = max(maxGain[j], p.gain(c, j, li))
		}
	}
	for a, sa := range c.slots {
		extra := -amount
		for j, s := range c.slots {
			if j != a {
				extra += int64(s.qty) * maxGain[j]
			}
		}
		q := int64(sa.qty)
		share := extra / q
		if extra%q != 0 && extra > 0 {
			share++ // ceil: q*share >= extra
		}
		for li := range cur {
			cur[li] = 0
			if sa.match[li] {
				cur[li] = max(0, p.gain(c, a, li)+share)
			}
		}
		try()
	}
	return opts
}

// chooseAttributions picks one attribution per ns rule to make the root
// bound, the sum over units of the per-line maximum, small. Rules sharing
// a scarce slot (bundles drawing on the same drinks) only gain when they
// attribute to it together, so the choice is joint: coordinate descent
// from each rule's own best, in level order, until no change lowers the
// sum (finite: the sum strictly decreases). Every choice is valid; this
// only tunes tightness.
func (p *problem) chooseAttributions() [][]int64 {
	nl := len(p.lines)
	opts := make([][][]int64, len(p.ns))
	pick := make([]int, len(p.ns))
	total := func(skip int, extra []int64) int64 {
		var sum int64
		for li := 0; li < nl; li++ {
			var m int64
			if extra != nil {
				m = extra[li]
			}
			for d := range p.ns {
				if d != skip {
					m = max(m, opts[d][pick[d]][li])
				}
			}
			sum += m * int64(p.lines[li].Qty)
		}
		return sum
	}
	for d, c := range p.ns {
		opts[d] = p.attribute(c)
		best := int64(math.MaxInt64)
		for i, v := range opts[d] {
			var sum int64
			for li, x := range v {
				sum += x * int64(p.lines[li].Qty)
			}
			if sum < best {
				best, pick[d] = sum, i
			}
		}
	}
	cur := total(-1, nil)
	for changed := true; changed; {
		changed = false
		for d := range p.ns {
			for i, v := range opts[d] {
				if i == pick[d] {
					continue
				}
				if t := total(d, v); t < cur {
					cur, pick[d], changed = t, i, true
				}
			}
		}
	}
	out := make([][]int64, len(p.ns))
	for d := range p.ns {
		out[d] = opts[d][pick[d]]
	}
	return out
}

func (c *cand) bundleAmount() int64 {
	if c.r.Benefit.Type == rules.BundlePrice {
		return c.r.Benefit.Amount
	}
	return 0
}

// capPrep fills c's dynamic-cap tables (see search.capOf).
func (p *problem) capPrep(c *cand) {
	c.sumQ = 0
	for _, s := range c.slots {
		c.sumQ += s.qty
	}
	c.capLines, c.capVal = c.capLines[:0], c.capVal[:0]
	c.unionLines = c.unionLines[:0]
	for li := range p.lines {
		for _, s := range c.slots {
			if s.match[li] {
				c.unionLines = append(c.unionLines, li)
				break
			}
		}
	}
	if c.r.Benefit.Type == rules.BundlePrice {
		for li := range p.lines {
			for _, s := range c.slots {
				if s.match[li] {
					c.capLines = append(c.capLines, li)
					c.capVal = append(c.capVal, p.lines[li].Item.UnitPrice)
					break
				}
			}
		}
	} else {
		for _, li := range c.slots[c.bslot].lines {
			c.capLines = append(c.capLines, li)
			c.capVal = append(c.capVal, unitSaving(c.r.Benefit, p.lines[li].Item.UnitPrice))
		}
	}
	if c.bslot >= 0 && c.slots[c.bslot].pick == rules.PickCheapest {
		c.capCheap = true
		for _, s := range c.slots {
			for li := range p.lines {
				if s.match[li] && !c.slots[c.bslot].match[li] {
					c.capCheap = false
				}
			}
		}
	}
	// By gross price descending: every per-unit saving is non-decreasing
	// in the price, so this is also saving order.
	idx := make([]int, len(c.capLines))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		pa, pb := p.lines[c.capLines[a]].Item.UnitPrice, p.lines[c.capLines[b]].Item.UnitPrice
		switch {
		case pa > pb:
			return -1
		case pa < pb:
			return 1
		}
		return 0
	})
	lines, vals := make([]int, len(idx)), make([]int64, len(idx))
	for i, k := range idx {
		lines[i], vals[i] = c.capLines[k], c.capVal[k]
	}
	c.capLines, c.capVal = lines, vals
}

// stackCap bounds what item rule c can save on the whole cart at gross
// prices, alone: at most kmax applications fit (repeat limit, units per
// slot, units in the union of its slots), each saving at most its best
// units.
func (p *problem) stackCap(c *cand) int64 {
	b := c.r.Benefit
	union, sumQ := 0, 0
	kmax := math.MaxInt
	for _, s := range c.slots {
		n := 0
		for _, li := range s.lines {
			n += p.lines[li].Qty
		}
		kmax = min(kmax, n/s.qty)
		sumQ += s.qty
	}
	var prices []int64
	for li := range p.lines {
		for _, s := range c.slots {
			if s.match[li] {
				union += p.lines[li].Qty
				for q := 0; q < p.lines[li].Qty; q++ {
					prices = append(prices, p.lines[li].Item.UnitPrice)
				}
				break
			}
		}
	}
	kmax = min(kmax, union/sumQ)
	if c.repeat > 0 {
		kmax = min(kmax, c.repeat)
	}
	if b.Type == rules.BundlePrice {
		// k applications save at most the k*sumQ dearest units less k*amount.
		sortDesc(prices)
		var best, top int64
		for k := 1; k <= kmax; k++ {
			for _, v := range prices[(k-1)*sumQ : k*sumQ] {
				top += v
			}
			best = max(best, top-int64(k)*b.Amount)
		}
		return best
	}
	var savings []int64
	for _, li := range c.slots[c.bslot].lines {
		v := unitSaving(b, p.lines[li].Item.UnitPrice)
		for q := 0; q < p.lines[li].Qty; q++ {
			savings = append(savings, v)
		}
	}
	sortDesc(savings)
	var sum int64
	for _, v := range savings[:min(len(savings), kmax*c.slots[c.bslot].qty)] {
		sum += v
	}
	return sum
}

// orderNominal is an order benefit's nominal saving at item subtotal s.
func orderNominal(b rules.Benefit, s int64) int64 {
	if b.Type == rules.OrderPercentOff {
		return percentOf(s, b.BasisPoint)
	}
	return min(b.Amount, s)
}

func sortDesc(v []int64) {
	slices.Sort(v)
	slices.Reverse(v)
}
