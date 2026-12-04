// Package pricing finds the lowest valid total for a cart under one compiled
// rule version (docs/ALGORITHM.md §2–5). It is pure: the evaluation time,
// customer facts and the deadline check are inputs; there is no I/O, clock or
// randomness, and money is int64 minor units.
package pricing

import (
	"errors"
	"fmt"

	"p3/internal/rules"
)

// Cart limits (docs/ALGORITHM.md §4, Limits).
const (
	MaxLines      = 100
	MaxQtyPerLine = 99
	MaxUnits      = 500
)

// DefaultWorkBudget is the quote work budget in work units.
const DefaultWorkBudget = 200_000

// checkEvery is how many work units pass between deadline checks.
const checkEvery = 256

// evidenceBudget caps the work spent per rule looking for a valid candidate
// that contains it (see search.evidence). It is a work cap, not a deadline,
// so reasons stay deterministic.
const evidenceBudget = 500

var errEvidenceFound = errors.New("evidence found")

// Search versions (docs/ALGORITHM.md §1, Search version). A version fixes
// traversal order, effective optimization flags and work accounting.
const (
	SearchV1PerUnit   = 1 // per-unit baseline, every optimization off
	SearchV2UnitClass = 2 // v1 + opt.unitclass
	SearchV3Decompose = 3 // v2 + opt.decompose
)

// DefaultSearchVersion is used for new quotes: v3 matches the oracle and the
// joint search (v2) on every tested cart and meets the representative
// latency target (docs/phases/phase-2.md).
const DefaultSearchVersion = SearchV3Decompose

var (
	// ErrInvalidInput means the request cannot be priced (bad quantity or
	// price, missing rules or context).
	ErrInvalidInput = errors.New("invalid_input")
	// ErrCartTooLarge means the cart exceeds a cart limit (HTTP 400).
	ErrCartTooLarge = errors.New("cart_too_large")
	// ErrSearchBudget means the winner was not proven within the deadline or
	// the work budget (HTTP 503). Errors wrapping it are *BudgetError.
	ErrSearchBudget = errors.New("search_budget_exceeded")
)

// BudgetError says which guard stopped the search and where.
type BudgetError struct {
	Stop  string // "work" or "deadline"
	Phase string // "prepare" (retrieval, eligibility, greedy) or "search"
	Work  int
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("search_budget_exceeded: %s limit reached during %s after %d work units", e.Stop, e.Phase, e.Work)
}

func (e *BudgetError) Unwrap() error { return ErrSearchBudget }

// Request is everything a price depends on. Input.Lines is the cart; prices
// come from the pinned catalog version, never from the client.
type Request struct {
	Rules *rules.Snapshot
	Input rules.EvalInput
}

// Options bound and configure the search. The zero value is the production
// default: DefaultSearchVersion, the default work budget, no deadline.
type Options struct {
	// SearchVersion selects the deterministic search behaviour; 0 means
	// DefaultSearchVersion. New quotes record the version they ran under;
	// replay always passes that recorded version explicitly, so changing the
	// default never changes how an existing quote replays.
	SearchVersion int
	// WorkBudget in work units; 0 means DefaultWorkBudget.
	WorkBudget int
	// Expired reports whether the wall-clock deadline has passed. It is
	// checked every checkEvery work units; nil means no deadline. The caller
	// owns the clock, so this package stays free of it.
	Expired func() bool
	// NoPrune disables bound pruning. Test and measurement only: it must not
	// change the winner, only the work.
	NoPrune bool
}

func (o Options) version() int {
	if o.SearchVersion == 0 {
		return DefaultSearchVersion
	}
	return o.SearchVersion
}

// Result is the proven winner.
type Result struct {
	Gross         int64
	ItemSavings   int64
	ItemSubtotal  int64 // S: gross minus item savings
	OrderSavings  int64
	Total         int64
	Applied       []AppliedRule // tie order
	Rejected      []Rejection   // every retrieved candidate not applied, tie order
	Units         []Unit        // (line, position) order
	SearchVersion int
	WorkBudget    int
	Stats         Stats
}

// AppliedRule is one chosen rule.
type AppliedRule struct {
	RuleID    string
	Benefit   rules.BenefitType
	Stackable bool
	Count     int     // applications; 1 for order rules
	Saving    int64   // actual saving
	Slots     [][]int // unit indices per pattern slot, ascending; nil for order rules
}

// Rejection is why a retrieved candidate was not applied.
type Rejection struct {
	RuleID string
	Reason string
}

// Rejection reasons decided by the search (stage-1 reasons come from
// internal/rules). Each needs the evidence ALGORITHM §5 describes.
const (
	ReasonNoMatchingUnits = "no_matching_units"
	ReasonWorseTotal      = "worse_total"
	ReasonTieBreak        = "tie_break"
	ReasonNotSelected     = "not_selected"
)

// Unit is one cart unit in the winner, with its stored allocation:
// Paid = Price − ItemDiscount − OrderDiscount, and Discounts itemises the
// same amount by rule in evaluation order (ALGORITHM §5).
type Unit struct {
	Line, Pos     int
	Price         int64
	ItemDiscount  int64 // non-stackable and stackable item discounts
	OrderDiscount int64 // this unit's share of the order savings
	Paid          int64
	Discounts     []UnitDiscount // positive amounts only, evaluation order
	Roles         []UnitRole
}

// UnitDiscount is one rule's discount on one unit.
type UnitDiscount struct {
	RuleID string
	Amount int64
}

// UnitRole is one (rule, slot) the unit is placed in.
type UnitRole struct {
	RuleID string
	Slot   int
	Role   rules.Role
	App    int // application index within the rule
}

// Stats are search diagnostics. They are not part of the stable pricing
// result (Phase 3 keeps them out of the trace hash).
type Stats struct {
	Retrieved   int   // candidates from the index
	Eligible    int   // passed stage 1
	Searched    int   // eligible with a possible application
	Work        int   // work units spent
	Nodes       int   // search nodes
	Leaves      int   // complete candidates evaluated
	Apps        int   // application vectors generated
	Pruned      int   // subtrees cut by the bound
	Components  int   // opt.decompose: components searched separately (0: joint search)
	GreedyTotal int64 // greedy incumbent total (gross when greedy found none)
	GreedyValid bool
}
