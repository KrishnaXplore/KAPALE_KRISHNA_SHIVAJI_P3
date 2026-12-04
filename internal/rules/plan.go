package rules

import (
	"errors"
	"sort"
	"time"
)

// Compiled plans are flat instruction arrays in prefix order. Each
// instruction records where its subtree ends, so all/any short-circuit by
// jumping to the next sibling. Children run in canonical order (normalised
// before compilation), so behaviour is a function of the checksum alone.
// Evaluation reads only the plan, the item or the prepared context, and does
// not allocate.

type selIns struct {
	op   SelOp
	kids int32
	end  int32 // index just past this subtree
	rng  Range
	name string
	strs []string // sorted
}

type selPlan []selIns

func compileSel(s *Selector) selPlan {
	var p selPlan
	var emit func(s *Selector)
	emit = func(s *Selector) {
		i := len(p)
		p = append(p, selIns{op: s.Op, kids: int32(len(s.Kids)), rng: s.Price, name: s.Name, strs: s.Strs})
		for _, k := range s.Kids {
			emit(k)
		}
		p[i].end = int32(len(p))
	}
	emit(s)
	return p
}

func (p selPlan) match(it *Item) bool { return p.eval(0, it) }

func (p selPlan) eval(i int32, it *Item) bool {
	in := &p[i]
	switch in.op {
	case SelAll:
		j := i + 1
		for k := int32(0); k < in.kids; k++ {
			if !p.eval(j, it) {
				return false
			}
			j = p[j].end
		}
		return true
	case SelAny:
		j := i + 1
		for k := int32(0); k < in.kids; k++ {
			if p.eval(j, it) {
				return true
			}
			j = p[j].end
		}
		return false
	case SelNot:
		return !p.eval(i+1, it)
	case SelSKU:
		return contains(in.strs, it.SKU)
	case SelCategory:
		return contains(in.strs, it.Category)
	case SelBrand:
		return contains(in.strs, it.Brand)
	case SelTagsAny:
		for _, t := range it.Tags {
			if contains(in.strs, t) {
				return true
			}
		}
		return false
	case SelTagsAll:
		for _, want := range in.strs {
			found := false
			for _, t := range it.Tags {
				if t == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	case SelUnitPrice:
		return in.rng.Contains(it.UnitPrice)
	case SelAttribute:
		for _, a := range it.Attrs {
			if a.Name == in.name && contains(in.strs, a.Value) {
				return true
			}
		}
		return false
	}
	return false
}

// contains reports whether sorted list l holds s.
func contains(l []string, s string) bool {
	if len(l) <= 8 {
		for _, v := range l {
			if v == s {
				return true
			}
		}
		return false
	}
	i := sort.SearchStrings(l, s)
	return i < len(l) && l[i] == s
}

type condIns struct {
	op   CondOp
	kids int32
	end  int32
	days uint8
	from int
	to   int
	rng  Range
	strs []string
	sel  selPlan // cart.qty
}

type condPlan []condIns

func compileCond(c *Cond) condPlan {
	var p condPlan
	var emit func(c *Cond)
	emit = func(c *Cond) {
		i := len(p)
		in := condIns{op: c.Op, kids: int32(len(c.Kids)), days: c.Days, from: c.FromMin, to: c.ToMin, rng: c.Range, strs: c.Strs}
		if c.Selector != nil {
			in.sel = compileSel(c.Selector)
		}
		p = append(p, in)
		for _, k := range c.Kids {
			emit(k)
		}
		p[i].end = int32(len(p))
	}
	emit(c)
	return p
}

func (p condPlan) eval(i int32, ctx *EvalContext) bool {
	in := &p[i]
	switch in.op {
	case CondAll:
		j := i + 1
		for k := int32(0); k < in.kids; k++ {
			if !p.eval(j, ctx) {
				return false
			}
			j = p[j].end
		}
		return true
	case CondAny:
		j := i + 1
		for k := int32(0); k < in.kids; k++ {
			if p.eval(j, ctx) {
				return true
			}
			j = p[j].end
		}
		return false
	case CondNot:
		return !p.eval(i+1, ctx)
	case CondBranch:
		return contains(in.strs, ctx.branch)
	case CondChannel:
		return contains(in.strs, ctx.channel)
	case CondDayOfWeek:
		return in.days&(1<<ctx.weekday) != 0
	case CondTimeOfDay:
		m := ctx.minute
		if in.from < in.to {
			return m >= in.from && m < in.to
		}
		return m >= in.from || m < in.to // wraps past midnight
	case CondVisits:
		return in.rng.Contains(ctx.facts.VisitsThisMonth)
	case CondSegment:
		for _, s := range ctx.facts.Segments {
			if contains(in.strs, s) {
				return true
			}
		}
		return false
	case CondGrossSubtotal:
		return in.rng.Contains(ctx.gross)
	case CondCartQty:
		var n int64
		for li := range ctx.lines {
			if in.sel.match(&ctx.lines[li].Item) {
				n += int64(ctx.lines[li].Qty)
			}
		}
		return in.rng.Contains(n)
	}
	return false
}

// ---- stage 1 ---------------------------------------------------------------

// Reason is why stage 1 rejected a rule. Values are in precedence order
// (docs/ALGORITHM.md §5): when several apply, the smallest non-zero wins.
type Reason uint8

const (
	Eligible Reason = iota
	ReasonRevoked
	ReasonDisabled
	ReasonOutsideWindow
	ReasonBranchOrChannel
	ReasonFactsUnavailable
	ReasonLimitUsed
	ReasonEligibilityFalse
)

var reasonCodes = [...]string{"", "revoked", "disabled", "outside_window", "branch_or_channel", "facts_unavailable", "limit_used", "eligibility_false"}

func (r Reason) String() string { return reasonCodes[r] }

// CustomerFacts are the pinned facts of one customer.
type CustomerFacts struct {
	VisitsThisMonth int64
	Segments        []string
	// Redemptions holds committed redemption times by limit_key.
	Redemptions map[string][]time.Time
}

// EvalInput is everything stage 1 depends on. The caller supplies the time
// (the gateway stamps it), the business timezone and the customer facts.
type EvalInput struct {
	At       time.Time
	Location *time.Location // business timezone; required
	Branch   string
	Channel  string
	Lines    []Line
	// Facts is nil when customer facts are unavailable (not loaded, load
	// failed). Rules that need them are rejected with facts_unavailable;
	// missing facts never count as zero visits or an unused limit.
	Facts *CustomerFacts
	// Revoked holds revoked rule IDs.
	Revoked map[string]bool
	// Business, when set, is the resolved business time and is used
	// instead of deriving it from At and Location. Quotes save it and
	// replay passes it back, so a later change to timezone data cannot
	// alter eligibility (Location is then not needed).
	Business *BusinessTime
}

// BusinessTime is the local time that stage-1 conditions read:
// day_of_week and time_of_day in the business timezone.
type BusinessTime struct {
	Weekday time.Weekday
	Minute  int // minute of the local day, 0..1439
}

// ResolveBusinessTime is at's business time in loc.
func ResolveBusinessTime(at time.Time, loc *time.Location) BusinessTime {
	local := at.In(loc)
	return BusinessTime{Weekday: local.Weekday(), Minute: local.Hour()*60 + local.Minute()}
}

// EvalContext is an EvalInput prepared once per request: the timezone is
// resolved and cart totals computed here, not per rule.
type EvalContext struct {
	at      time.Time
	weekday time.Weekday
	minute  int
	branch  string
	channel string
	lines   []Line
	gross   int64
	facts   *CustomerFacts
	revoked map[string]bool
}

// ErrBadContext reports an EvalInput that cannot be evaluated.
var ErrBadContext = errors.New("rules: invalid evaluation context")

// NewEvalContext prepares in for repeated rule evaluation.
func NewEvalContext(in EvalInput) (EvalContext, error) {
	if in.At.IsZero() {
		return EvalContext{}, ErrBadContext
	}
	var bt BusinessTime
	switch {
	case in.Business != nil:
		bt = *in.Business
		if bt.Weekday < time.Sunday || bt.Weekday > time.Saturday || bt.Minute < 0 || bt.Minute >= 24*60 {
			return EvalContext{}, ErrBadContext
		}
	case in.Location != nil:
		bt = ResolveBusinessTime(in.At, in.Location)
	default:
		return EvalContext{}, ErrBadContext
	}
	c := EvalContext{
		at: in.At, weekday: bt.Weekday, minute: bt.Minute,
		branch: in.Branch, channel: in.Channel, lines: in.Lines, facts: in.Facts, revoked: in.Revoked,
	}
	for _, l := range in.Lines {
		if l.Qty < 0 || l.Item.UnitPrice < 0 || l.Item.UnitPrice > MaxMoney || l.Qty > 1_000_000 {
			return EvalContext{}, ErrBadContext
		}
		c.gross += l.Item.UnitPrice * int64(l.Qty)
		if c.gross > MaxSafeInteger {
			return EvalContext{}, ErrBadContext
		}
	}
	return c, nil
}
