// Package rules implements the typed, composable promotion rule language
// (schema v1, docs/ALGORITHM.md §1): strict decoding and validation, stage
// classification, canonical checksum, compiled evaluation plans and the
// candidate index. It is pure: no I/O, no clock, no randomness; evaluation
// time and customer facts are inputs.
package rules

import "time"

// SchemaVersion is the only rule-set schema this package accepts.
const SchemaVersion = 1

// Complexity limits from Phase 0 (docs/ALGORITHM.md §1, §4).
const (
	MaxRules            = 2000
	MaxSlots            = 4
	MaxSlotQty          = 20
	MaxRepeat           = 50
	MaxExprDepth        = 6
	MaxExprNodes        = 32
	MaxSelectorLeaves   = 16
	MaxFallbackRules    = 100
	MaxErrors           = 100
	MaxMoney            = int64(10_000_000_000)
	MaxSafeInteger      = int64(1<<53 - 1)
	MaxBasisPoints      = 10000
	MaxPriority         = 1000
	MaxLimitCount       = 100
	MaxLimitWindowHours = 8784
	MaxInListItems      = 200
)

// Item is what selectors read: the attributes of one catalog item. Catalog
// versioning is Phase 4; this is the minimal model the rule language needs.
type Item struct {
	SKU       string
	Category  string
	Brand     string
	Tags      []string
	Attrs     []Attr
	UnitPrice int64 // minor units
}

// Attr is one named item attribute.
type Attr struct{ Name, Value string }

// Line is a cart line: an item and how many units of it.
type Line struct {
	Item Item
	Qty  int
}

// Role of a pattern slot.
type Role uint8

const (
	RoleQualifier Role = iota + 1 // consumed, not discounted
	RoleTarget                    // consumed and discounted
)

func (r Role) String() string { return [...]string{"", "qualifier", "target"}[r] }

// Pick strategy of a pattern slot.
type Pick uint8

const (
	PickAny Pick = iota
	PickCheapest
	PickMostExpensive
)

func (p Pick) String() string { return [...]string{"any", "cheapest", "most_expensive"}[p] }

// BenefitType is what a rule gives.
type BenefitType uint8

const (
	PercentOff BenefitType = iota + 1
	AmountOff
	UnitPrice
	BundlePrice
	OrderPercentOff
	OrderAmountOff
)

var benefitNames = [...]string{"", "percent_off", "amount_off", "unit_price", "bundle_price", "order_percent_off", "order_amount_off"}

func (b BenefitType) String() string { return benefitNames[b] }

// IsOrder reports whether the benefit discounts the order rather than units.
func (b BenefitType) IsOrder() bool { return b == OrderPercentOff || b == OrderAmountOff }

// Range is an inclusive integer range [Lo, Hi].
type Range struct{ Lo, Hi int64 }

// Contains reports whether v is in the range.
func (r Range) Contains(v int64) bool { return v >= r.Lo && v <= r.Hi }

var fullRange = Range{Lo: -MaxSafeInteger, Hi: MaxSafeInteger}

// SelOp is a selector node kind.
type SelOp uint8

const (
	SelAll SelOp = iota + 1
	SelAny
	SelNot
	SelSKU
	SelCategory
	SelBrand
	SelTagsAny
	SelTagsAll
	SelUnitPrice
	SelAttribute
)

// Selector is a typed predicate over one item. Leaf value lists are sorted
// and de-duplicated; And/Or children are in canonical order.
type Selector struct {
	Op    SelOp
	Kids  []*Selector
	Strs  []string // SKU, category, brand, tags, attribute values
	Name  string   // attribute name
	Price Range    // unit price
}

// CondOp is an eligibility node kind.
type CondOp uint8

const (
	CondAll CondOp = iota + 1
	CondAny
	CondNot
	CondBranch
	CondChannel
	CondDayOfWeek
	CondTimeOfDay
	CondVisits
	CondSegment
	CondGrossSubtotal
	CondCartQty
)

// Cond is a stage-1 eligibility predicate.
type Cond struct {
	Op       CondOp
	Kids     []*Cond
	Strs     []string // branch, channel, segment
	Days     uint8    // bit d set = weekday d (time.Weekday) allowed
	FromMin  int      // time_of_day [FromMin, ToMin) minutes; wraps midnight if FromMin > ToMin
	ToMin    int
	Range    Range     // visits, gross subtotal, cart qty
	Selector *Selector // cart.qty
}

// Slot is one pattern slot.
type Slot struct {
	Name     string
	Selector *Selector
	Qty      int
	Role     Role
	Pick     Pick
}

// Benefit is what one application, or the order, gets.
type Benefit struct {
	Type       BenefitType
	Slot       string // percent_off, amount_off, unit_price
	SlotIndex  int    // index of Slot in the pattern, -1 if none
	BasisPoint int64  // percent benefits
	Amount     int64  // amount benefits, unit_price, bundle_price
}

// CustomerLimit allows Count redemptions per WindowHours elapsed hours.
type CustomerLimit struct {
	Count       int
	WindowHours int
}

// Policy is how a rule interacts with others.
type Policy struct {
	Priority         int
	Stackable        bool
	Standalone       bool
	ExclusivityGroup string // empty: none
	RepeatMax        int    // 0: unlimited
	Limit            *CustomerLimit
}

// Availability is the stage-1 window, branches and channels.
type Availability struct {
	From, To time.Time // zero: open; half-open [From, To)
	Branches []string  // sorted; ["*"] means all
	Channels []string  // sorted; ["*"] means all
}

// Rule is one validated promotion with defaults applied.
type Rule struct {
	ID           string
	LimitKey     string
	Name         string
	Template     string
	Enabled      bool
	Availability Availability
	Eligibility  *Cond // nil: always true
	Pattern      []Slot
	Benefit      Benefit
	Requires     *Range // items_subtotal range; nil: none
	Policy       Policy
}

// NeedsCustomerFacts reports whether stage 1 for this rule depends on
// customer facts (a customer limit or a customer.* predicate).
func (r *Rule) NeedsCustomerFacts() bool {
	return r.Policy.Limit != nil || condUsesCustomer(r.Eligibility)
}

func condUsesCustomer(c *Cond) bool {
	if c == nil {
		return false
	}
	if c.Op == CondVisits || c.Op == CondSegment {
		return true
	}
	for _, k := range c.Kids {
		if condUsesCustomer(k) {
			return true
		}
	}
	return false
}
