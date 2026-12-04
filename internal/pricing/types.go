// Package pricing finds the lowest valid price for a cart under one immutable
// rule version. It is pure: time and customer facts are inputs, there is no
// I/O, no clock and no randomness, and money is integer minor units.
package pricing

import (
	"errors"
	"time"

	rules "p3/internal/legacy/rules6"
)

// Limits that keep every intermediate sum inside int64.
const (
	MaxUnits       = 1000
	MaxUnitPrice   = int64(10_000_000_000) // minor units
	DefaultMaxWork = 200_000
)

var (
	// ErrInvalidInput means the cart or rule set cannot be priced.
	ErrInvalidInput = errors.New("pricing: invalid input")
	// ErrSearchBudget means optimality was not proven within the work budget.
	ErrSearchBudget = errors.New("search_budget_exceeded")
)

// Line is one cart line. Units of a line are identical.
type Line struct {
	SKU       string
	Category  string
	UnitPrice int64 // minor units
	Qty       int
}

// Context is where and when the cart is priced. The gateway stamps At.
type Context struct {
	At      time.Time
	Branch  string
	Channel string
}

// Facts are the pinned customer facts the price depends on.
type Facts struct {
	// VisitsThisMonth is the completed-order count in the current business month.
	VisitsThisMonth int
	// LastRedeemed is the last successful redemption time per stable rule ID.
	LastRedeemed map[string]time.Time
}

// Input is everything a price depends on.
type Input struct {
	Rules   *rules.RuleSet
	Lines   []Line
	Context Context
	Facts   Facts
}

// Options bound the search.
type Options struct {
	MaxWork int  // work units; 0 means DefaultMaxWork
	NoPrune bool // disable bound pruning (for measuring the bound's effect)
}

// Role is what a unit does in a non-stackable item application.
type Role uint8

const (
	RoleNone       Role = iota
	RoleDiscounted      // percent_off / amount_off unit
	RoleQualifier       // bxgy buy unit
	RoleReward          // bxgy free unit
	RoleComponent       // bundle component unit
)

func (r Role) String() string {
	return [...]string{"none", "discounted", "qualifier", "reward", "component"}[r]
}

// Applied is one rule that changed the price.
type Applied struct {
	RuleID string
	Type   rules.Type
	Saving int64
}

// UnitResult is one cart unit and the non-stackable application holding it.
type UnitResult struct {
	Line   int
	Index  int
	Price  int64
	RuleID string // empty if no non-stackable item rule holds the unit
	App    int
	Role   Role
}

// Result is the proven best price.
type Result struct {
	Gross         int64
	ItemDiscount  int64
	OrderDiscount int64
	Total         int64
	Applied       []Applied // tie order: priority desc, id asc
	Units         []UnitResult
	GreedyTotal   int64 // the greedy incumbent's total, for comparison
	Work          int   // work units spent
}
