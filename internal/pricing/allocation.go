package pricing

import (
	"errors"
	"fmt"
)

// addDiscount records amount of rule id on the unit, merging repeated
// amounts of the same rule (a unit can be touched once per application).
func (u *Unit) addDiscount(id string, amount int64) {
	if amount == 0 {
		return
	}
	if n := len(u.Discounts); n > 0 && u.Discounts[n-1].RuleID == id {
		u.Discounts[n-1].Amount += amount
		return
	}
	u.Discounts = append(u.Discounts, UnitDiscount{RuleID: id, Amount: amount})
}

// allocateOrder spreads one order rule's actual saving v over the
// remaining line balances by largest remainder (ties to the last line),
// then over each line's units (ties to the last unit), and subtracts it
// from the balances before the next order rule (ALGORITHM §5). v never
// exceeds the sum of the balances (it is capped at the payable amount), so
// no share exceeds its balance and no balance goes negative.
func (s *search) allocateOrder(res *Result, id string, v int64) {
	if v == 0 {
		return
	}
	p := s.p
	lineBal := make([]int64, len(p.lines))
	for li, l := range p.lines {
		for u := p.start[li]; u < p.start[li]+l.Qty; u++ {
			lineBal[li] += s.bal[u]
		}
	}
	for li, share := range allocate(v, lineBal) {
		if share == 0 {
			continue
		}
		first, n := p.start[li], p.lines[li].Qty
		for i, a := range allocate(share, s.bal[first:first+n]) {
			if a == 0 {
				continue
			}
			u := first + i
			s.bal[u] -= a
			res.Units[u].OrderDiscount += a
			res.Units[u].addDiscount(id, a)
		}
	}
}

// LineTotal is one cart line's totals, summed from its units' allocation
// records (the API's line fields are never computed another way).
type LineTotal struct {
	Line                  int
	Gross, Discount, Paid int64
}

// LineTotals sums the unit allocation records per line, in line order.
func (res *Result) LineTotals() []LineTotal {
	var out []LineTotal
	for _, u := range res.Units {
		if len(out) == 0 || out[len(out)-1].Line != u.Line {
			out = append(out, LineTotal{Line: u.Line})
		}
		l := &out[len(out)-1]
		l.Gross += u.Price
		l.Discount += u.ItemDiscount + u.OrderDiscount
		l.Paid += u.Paid
	}
	return out
}

// ErrMoney reports a broken money invariant (ALGORITHM §5, M1–M5).
var ErrMoney = errors.New("pricing: money invariant broken")

func moneyErr(f string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrMoney, fmt.Sprintf(f, a...))
}

// CheckMoney checks invariants M1–M4 on a result: totals reconcile, every
// rule's allocations sum to its actual saving, unit paid amounts sum to the
// total, and no unit discount is negative or above the unit price. Phase 8's
// invariant checker runs it over stored quotes.
func CheckMoney(res *Result) error {
	// M1
	if res.Gross-res.ItemSavings != res.ItemSubtotal || res.ItemSubtotal-res.OrderSavings != res.Total || res.Total < 0 {
		return moneyErr("M1: gross %d − item %d − order %d ≠ total %d (S %d)", res.Gross, res.ItemSavings, res.OrderSavings, res.Total, res.ItemSubtotal)
	}
	byRule := map[string]int64{}
	var item, order, paid, gross int64
	for _, u := range res.Units {
		// M4
		if u.ItemDiscount < 0 || u.OrderDiscount < 0 || u.ItemDiscount+u.OrderDiscount > u.Price {
			return moneyErr("M4: unit %d#%d discounts %d+%d outside [0, %d]", u.Line, u.Pos, u.ItemDiscount, u.OrderDiscount, u.Price)
		}
		if u.Paid != u.Price-u.ItemDiscount-u.OrderDiscount || u.Paid < 0 {
			return moneyErr("M3: unit %d#%d paid %d ≠ %d − %d − %d", u.Line, u.Pos, u.Paid, u.Price, u.ItemDiscount, u.OrderDiscount)
		}
		var sum int64
		for _, d := range u.Discounts {
			if d.Amount <= 0 {
				return moneyErr("M4: unit %d#%d discount %d from %s", u.Line, u.Pos, d.Amount, d.RuleID)
			}
			sum += d.Amount
			byRule[d.RuleID] += d.Amount
		}
		if sum != u.ItemDiscount+u.OrderDiscount {
			return moneyErr("M2: unit %d#%d itemised discounts %d ≠ %d", u.Line, u.Pos, sum, u.ItemDiscount+u.OrderDiscount)
		}
		item, order, paid, gross = item+u.ItemDiscount, order+u.OrderDiscount, paid+u.Paid, gross+u.Price
	}
	// M2
	if gross != res.Gross || item != res.ItemSavings || order != res.OrderSavings {
		return moneyErr("M2: units gross %d item %d order %d, result %d %d %d", gross, item, order, res.Gross, res.ItemSavings, res.OrderSavings)
	}
	for _, a := range res.Applied {
		if byRule[a.RuleID] != a.Saving {
			return moneyErr("M2: %s allocated %d, saving %d", a.RuleID, byRule[a.RuleID], a.Saving)
		}
		delete(byRule, a.RuleID)
	}
	if len(byRule) > 0 {
		return moneyErr("M2: allocations of rules not applied")
	}
	// M3
	if paid != res.Total {
		return moneyErr("M3: Σ paid %d ≠ total %d", paid, res.Total)
	}
	return nil
}

// UnitRef names one cart unit.
type UnitRef struct{ Line, Pos int }

// Refund errors.
var (
	ErrUnknownUnit   = errors.New("pricing: refund of a unit not in the order")
	ErrDuplicateUnit = errors.New("pricing: unit refunded twice")
)

// Refund returns the amount refunded for the given units: the sum of their
// stored paid amounts. Current rules, prices and rounding play no part. A
// unit not in units, or listed twice, is an error.
func Refund(units []Unit, refs []UnitRef) (int64, error) {
	idx := make(map[UnitRef]int, len(units))
	for i, u := range units {
		idx[UnitRef{u.Line, u.Pos}] = i
	}
	seen := make(map[UnitRef]bool, len(refs))
	var total int64
	for _, r := range refs {
		i, ok := idx[r]
		if !ok {
			return 0, fmt.Errorf("%w: %d#%d", ErrUnknownUnit, r.Line, r.Pos)
		}
		if seen[r] {
			return 0, fmt.Errorf("%w: %d#%d", ErrDuplicateUnit, r.Line, r.Pos)
		}
		seen[r] = true
		total += units[i].Paid
	}
	return total, nil
}

// CheckRefunds checks M5 over an order's stored units and every unit
// refunded so far: each unit at most once, and Σ refunded ≤ Σ paid.
func CheckRefunds(units []Unit, refunded []UnitRef) error {
	got, err := Refund(units, refunded)
	if err != nil {
		return moneyErr("M5: %v", err)
	}
	var paid int64
	for _, u := range units {
		paid += u.Paid
	}
	if got > paid {
		return moneyErr("M5: refunded %d > paid %d", got, paid)
	}
	return nil
}
