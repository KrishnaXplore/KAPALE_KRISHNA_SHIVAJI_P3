// Package rules6 is the phase 1a prototype (six fixed rule types), kept until
// phase 2 replaces internal/pricing. It holds the promotion rule model, publish-time validation and
// compilation into candidate indexes. It is pure: no I/O, no clock.
package rules6

import "time"

// Type is a supported promotion type. New types need a code change.
type Type string

const (
	PercentOff     Type = "percent_off"
	AmountOff      Type = "amount_off"
	BuyXGetY       Type = "bxgy"
	Bundle         Type = "bundle"
	OrderThreshold Type = "order_threshold"
	NthVisit       Type = "nth_visit"
)

// IsOrderLevel reports whether the type discounts the order rather than units.
// Order-level rules consume no units.
func (t Type) IsOrderLevel() bool { return t == OrderThreshold || t == NthVisit }

// Wildcard matches any branch or channel.
const Wildcard = "*"

// Selector targets cart units by exact SKU or by category. Exactly one is set.
type Selector struct {
	SKU      string
	Category string
}

// Matches reports whether a unit with this SKU and category is selected.
func (s Selector) Matches(sku, category string) bool {
	if s.SKU != "" {
		return s.SKU == sku
	}
	return s.Category == category
}

// Requirement is a selector with a unit quantity (bxgy buy/get, bundle component).
type Requirement struct {
	Selector
	Qty int
}

// Benefit is the discount an order-level rule gives: exactly one of PercentBP
// (basis points, 1..10000) or Amount (minor units, > 0).
type Benefit struct {
	PercentBP int64
	Amount    int64
}

// Window is a half-open validity interval [From, To). A zero bound is open.
type Window struct {
	From time.Time
	To   time.Time
}

// Contains reports whether t falls in [From, To).
func (w Window) Contains(t time.Time) bool {
	if !w.From.IsZero() && t.Before(w.From) {
		return false
	}
	if !w.To.IsZero() && !t.Before(w.To) {
		return false
	}
	return true
}

// Rule is one validated promotion. Only the fields for its Type are set.
type Rule struct {
	ID               string
	Type             Type
	Priority         int
	ExclusivityGroup string // empty: no group
	Stackable        bool
	Window           Window
	Branches         []string // sorted; contains Wildcard for all
	Channels         []string // sorted; contains Wildcard for all

	// LimitDays > 0 limits redemption to once per customer per LimitDays*24 hours.
	LimitDays int

	// percent_off, amount_off
	Target    Selector
	PercentBP int64 // percent_off: basis points, 1..10000
	Amount    int64 // amount_off: minor units per unit, > 0
	MinQty    int   // percent_off, amount_off: minimum eligible units, >= 1

	// bxgy
	Buy Requirement
	Get Requirement

	// bundle
	Components  []Requirement
	BundlePrice int64 // minor units, >= 0

	// order_threshold
	MinSubtotal int64 // minor units, >= 0

	// nth_visit
	N int // the Nth completed order in the month, >= 1

	// order_threshold, nth_visit
	Benefit Benefit
}

// LimitHours is the redemption window in elapsed hours (0 if unlimited).
func (r *Rule) LimitHours() int { return r.LimitDays * 24 }

// InWindow reports whether the rule is valid at evaluation time t.
func (r *Rule) InWindow(t time.Time) bool { return r.Window.Contains(t) }

// AvailableAt reports whether the rule applies to this branch and channel.
func (r *Rule) AvailableAt(branch, channel string) bool {
	return contains(r.Branches, branch) && contains(r.Channels, channel)
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == Wildcard || s == v {
			return true
		}
	}
	return false
}

// Selectors returns every selector the rule uses, for indexing.
func (r *Rule) Selectors() []Selector {
	switch r.Type {
	case PercentOff, AmountOff:
		return []Selector{r.Target}
	case BuyXGetY:
		return []Selector{r.Buy.Selector, r.Get.Selector}
	case Bundle:
		out := make([]Selector, len(r.Components))
		for i, c := range r.Components {
			out[i] = c.Selector
		}
		return out
	}
	return nil
}
