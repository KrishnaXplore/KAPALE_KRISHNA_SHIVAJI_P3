// Package cpsat is the CP-SAT pricing model of the Phase 2 comparison
// (docs/phases/phase-2.md §2). It is harness-only: the model is built and
// solved by OR-Tools in a Python child process (model.py), never by the
// production service. This side runs retrieval, stage 1, slot matching and
// the support check, and sends the problem as one JSON line.
//
// Supported subset (model.py has the encoding). Exact for:
//   - non-stackable item rules priced at gross: per-unit benefits, one-unit
//     bundles, bundles of two one-unit slots (application a pairs the a-th
//     unit of each slot), and other bundles whose every application saves;
//     slot quantities, repeat limits, unit capacity, pick slots (§3);
//   - stackable item rules with one qty-1 "any" slot and a per-unit
//     benefit, on any units (balances before the stackable stage fall into
//     classes with known values; at most 8 such rules per line);
//   - exclusivity groups, standalone, stage-3 ranges on the final item
//     subtotal, and the whole order stage.
//
// Unsupported (an *Unsupported naming the kind and the rule):
//   - stackable item rules of any other shape (a pick slot draws on a pool
//     ordered by variable balances; multi-unit applications are dealt in
//     unit order and must each save);
//   - a non-stackable rule whose target lines mix zero and positive
//     savings with more than one target per application or in a pick
//     slot, or a bundle of another shape whose applications may not save
//     (both depend on how sorted units are dealt to applications);
//   - a bundle of another shape on a line a stackable rule can touch (its
//     largest-remainder split depends on the application's units), or more
//     than 8 stackable rules on one line (reported by model.py).
//
// Rules that can never apply (no target can save, no application is worth
// more than its price, an order rule whose pattern cannot be filled) are
// dropped; that is exact.
//
// Proofs. The first objective proves the price (Result.PriceProven); the
// ADR 0008 tie-break then runs as successive objectives (rules in tie
// order, then counts and units rule by rule). Result.WinnerProven is set
// only when every one of those solves is proven optimal too.
package cpsat

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"slices"
	"sort"
	"time"

	"p3/internal/rules"
)

// ErrUnsupported is wrapped by every *Unsupported.
var ErrUnsupported = errors.New("cpsat: unsupported case")

// ErrDeadline means no proof of the price within the time limit.
var ErrDeadline = errors.New("cpsat: price not proven within the time limit")

// Unsupported kinds.
const (
	KindStackShape = "stackable rule shape"
	KindBundle     = "bundle with non-saving applications"
	KindMixedSave  = "mixed zero/positive target savings"
	KindModel      = "model limit" // reported by model.py
)

// Unsupported is the support check's verdict.
type Unsupported struct{ Kind, Rule string }

func (u *Unsupported) Error() string {
	return fmt.Sprintf("cpsat: unsupported case: %s (%s)", u.Kind, u.Rule)
}

func (u *Unsupported) Unwrap() error { return ErrUnsupported }

// Options for one solve.
type Options struct {
	Workers   int           // CP-SAT workers; 0 means 8
	TimeLimit time.Duration // for all solves together; 0 means 10 s
}

// Applied is one chosen rule.
type Applied struct {
	RuleID string
	Count  int
	Slots  [][]int // nil for order rules
}

// Stats describe one solve.
type Stats struct {
	Vars, Constraints int
	Solves            int
	BuildMs, SolveMs  float64 // in the child: model build, CP-SAT time
	PriceMs           float64 // in the child: build + the solve that proves the price
	Wall              time.Duration
	Workers           int
	PeakRSS           int64 // child process peak RSS so far (bytes)
}

// Result of a solve.
type Result struct {
	Total        int64
	PriceProven  bool
	WinnerProven bool
	Applied      []Applied // tie order; set when WinnerProven
	Stats        Stats
}

// Solver owns one Python child process.
type Solver struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

// Start launches python (the interpreter with OR-Tools installed) on
// model.py.
func Start(python, script string) (*Solver, error) {
	cmd := exec.Command(python, script)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Solver{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 1<<20)}, nil
}

// Close stops the child.
func (s *Solver) Close() error {
	s.in.Close()
	return s.cmd.Wait()
}

type jLine struct {
	Qty   int   `json:"qty"`
	Price int64 `json:"price"`
}

type jSlot struct {
	Qty   int   `json:"qty"`
	Pick  bool  `json:"pick"`
	Lines []int `json:"lines"`
	Order []int `json:"order,omitempty"`
}

type jBenefit struct {
	Type   string `json:"type"`
	BP     int64  `json:"bp"`
	Amount int64  `json:"amount"`
}

type jItem struct {
	Snap       int      `json:"snap"`
	Stackable  bool     `json:"stackable"`
	Group      int      `json:"group"`
	Standalone bool     `json:"standalone"`
	Kmax       int      `json:"kmax"`
	Lo         *int64   `json:"lo,omitempty"`
	Hi         *int64   `json:"hi,omitempty"`
	Slots      []jSlot  `json:"slots"`
	Kind       string   `json:"kind"` // unit | pair | bundle
	Benefit    jBenefit `json:"benefit"`
	BSlot      int      `json:"bslot"`
	Save       []int64  `json:"save,omitempty"`  // per benefit-slot line
	After      []int64  `json:"after,omitempty"` // balance after, per line
	Amount     int64    `json:"amount"`
}

type jOrder struct {
	Snap       int    `json:"snap"`
	Group      int    `json:"group"`
	Standalone bool   `json:"standalone"`
	Stackable  bool   `json:"stackable"`
	Lo         *int64 `json:"lo,omitempty"`
	Hi         *int64 `json:"hi,omitempty"`
	BP         *int64 `json:"bp,omitempty"`
	Amount     int64  `json:"amount"`
}

type jProblem struct {
	Lines     []jLine  `json:"lines"`
	Gross     int64    `json:"gross"`
	Items     []jItem  `json:"items"`
	Orders    []jOrder `json:"orders"`
	Workers   int      `json:"workers"`
	TimeLimit float64  `json:"time_limit"`
}

type jApplied struct {
	Snap  int     `json:"snap"`
	Count int     `json:"count"`
	Slots [][]int `json:"slots"`
}

type jAnswer struct {
	Status       string     `json:"status"`
	Error        string     `json:"error"`
	Total        int64      `json:"total"`
	PriceProven  bool       `json:"price_proven"`
	WinnerProven bool       `json:"winner_proven"`
	Applied      []jApplied `json:"applied"`
	Vars         int        `json:"vars"`
	Constraints  int        `json:"constraints"`
	Solves       int        `json:"solves"`
	BuildMs      float64    `json:"build_ms"`
	SolveMs      float64    `json:"solve_ms"`
	PriceMs      float64    `json:"price_ms"`
	Workers      int        `json:"workers"`
	PeakRSS      int64      `json:"peak_rss_bytes"`
}

// Solve prices one request.
func (s *Solver) Solve(snap *rules.Snapshot, in rules.EvalInput, opt Options) (*Result, error) {
	start := time.Now()
	if opt.Workers <= 0 {
		opt.Workers = 8
	}
	if opt.TimeLimit <= 0 {
		opt.TimeLimit = 10 * time.Second
	}
	p, ids, err := build(snap, in)
	if err != nil {
		return nil, err
	}
	p.Workers, p.TimeLimit = opt.Workers, opt.TimeLimit.Seconds()
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if _, err := s.in.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	line, err := s.out.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("cpsat child: %w", err)
	}
	var a jAnswer
	if err := json.Unmarshal(line, &a); err != nil {
		return nil, err
	}
	st := Stats{Vars: a.Vars, Constraints: a.Constraints, Solves: a.Solves, BuildMs: a.BuildMs, SolveMs: a.SolveMs, PriceMs: a.PriceMs, Workers: a.Workers, PeakRSS: a.PeakRSS, Wall: time.Since(start)}
	switch a.Status {
	case "error":
		return nil, fmt.Errorf("cpsat child: %s", a.Error)
	case "unsupported":
		return nil, &Unsupported{KindModel, a.Error}
	case "no_solution":
		return &Result{Stats: st}, ErrDeadline
	}
	res := &Result{Total: a.Total, PriceProven: a.PriceProven, WinnerProven: a.WinnerProven, Stats: st}
	if !a.PriceProven {
		return res, ErrDeadline
	}
	for _, ap := range a.Applied {
		res.Applied = append(res.Applied, Applied{RuleID: ids[ap.Snap], Count: ap.Count, Slots: ap.Slots})
	}
	return res, nil
}

// build runs retrieval and stage 1, checks support and writes the problem.
func build(snap *rules.Snapshot, in rules.EvalInput) (p jProblem, ids map[int]string, err error) {
	ctx, err := rules.NewEvalContext(in)
	if err != nil {
		return p, nil, err
	}
	ids = map[int]string{}
	for _, l := range in.Lines {
		p.Lines = append(p.Lines, jLine{Qty: l.Qty, Price: l.Item.UnitPrice})
		p.Gross += int64(l.Qty) * l.Item.UnitPrice
	}
	groups := map[string]int{}
	group := func(g string) int {
		if g == "" {
			return -1
		}
		if _, ok := groups[g]; !ok {
			groups[g] = len(groups)
		}
		return groups[g]
	}
	rng := func(r *rules.Range) (*int64, *int64) {
		if r == nil {
			return nil, nil
		}
		lo, hi := r.Lo, r.Hi
		return &lo, &hi
	}
	cands := snap.Candidates(in.Lines, nil)
	slices.Sort(cands)
	for _, si := range cands {
		if snap.Eligible(si, &ctx) != rules.Eligible {
			continue
		}
		r := snap.Rule(si)
		ids[si] = r.ID
		match := make([][]int, len(r.Pattern))
		for j := range r.Pattern {
			for li := range in.Lines {
				if snap.SlotMatches(si, j, &in.Lines[li].Item) {
					match[j] = append(match[j], li)
				}
			}
		}
		lo, hi := rng(r.Requires)
		b := r.Benefit
		if b.Type.IsOrder() {
			if !present(r, match, in.Lines) {
				continue
			}
			o := jOrder{Snap: si, Group: group(r.Policy.ExclusivityGroup), Standalone: r.Policy.Standalone, Stackable: r.Policy.Stackable, Lo: lo, Hi: hi, Amount: b.Amount}
			if b.Type == rules.OrderPercentOff {
				bp := b.BasisPoint
				o.BP = &bp
			}
			p.Orders = append(p.Orders, o)
			continue
		}
		if r.Policy.Stackable && (len(r.Pattern) != 1 || r.Pattern[0].Qty != 1 || r.Pattern[0].Pick != rules.PickAny || b.Type == rules.BundlePrice) {
			return p, nil, &Unsupported{KindStackShape, r.ID}
		}
		it := jItem{Snap: si, Stackable: r.Policy.Stackable, Group: group(r.Policy.ExclusivityGroup), Standalone: r.Policy.Standalone,
			Lo: lo, Hi: hi, Amount: b.Amount, Benefit: benefit(b), Kind: "unit"}
		if b.Type != rules.BundlePrice {
			it.BSlot = b.SlotIndex
		}
		kmax, union, sumQ := math.MaxInt, map[int]bool{}, 0
		for j, sl := range r.Pattern {
			n := 0
			for _, li := range match[j] {
				n += in.Lines[li].Qty
				union[li] = true
			}
			kmax = min(kmax, n/sl.Qty)
			sumQ += sl.Qty
			js := jSlot{Qty: sl.Qty, Pick: sl.Pick != rules.PickAny, Lines: match[j]}
			if js.Pick {
				js.Order = poolOrder(match[j], in.Lines, sl.Pick == rules.PickMostExpensive)
			}
			it.Slots = append(it.Slots, js)
		}
		nu := 0
		for li := range union {
			nu += in.Lines[li].Qty
		}
		kmax = min(kmax, nu/max(sumQ, 1))
		if rm := r.Policy.RepeatMax; rm > 0 {
			kmax = min(kmax, rm)
		}
		if kmax <= 0 {
			continue
		}
		it.Kmax = kmax
		switch {
		case b.Type == rules.BundlePrice && len(r.Pattern) == 2 && r.Pattern[0].Qty == 1 && r.Pattern[1].Qty == 1:
			it.Kind = "pair" // per-pair savings and validity in model.py
		case b.Type == rules.BundlePrice && len(r.Pattern) == 1 && r.Pattern[0].Qty == 1:
			// one unit per application: saving price - amount, balance amount
			drop, ok := it.perLine(in.Lines, func(price int64) (int64, int64) { return price - b.Amount, b.Amount })
			if !ok {
				continue
			}
			if drop && it.Slots[0].Pick {
				return p, nil, &Unsupported{KindMixedSave, r.ID}
			}
		case b.Type == rules.BundlePrice:
			it.Kind = "bundle"
			var lo, hi int64
			for j, sl := range r.Pattern {
				mn, mx := int64(math.MaxInt64), int64(0)
				for _, li := range match[j] {
					mn, mx = min(mn, in.Lines[li].Item.UnitPrice), max(mx, in.Lines[li].Item.UnitPrice)
				}
				lo += int64(sl.Qty) * mn
				hi += int64(sl.Qty) * mx
			}
			switch {
			case hi <= b.Amount:
				continue // no application can save
			case lo <= b.Amount:
				return p, nil, &Unsupported{KindBundle, r.ID}
			}
		case r.Policy.Stackable:
			// savings follow the balances; model.py enumerates them
		default:
			drop, ok := it.perLine(in.Lines, func(price int64) (int64, int64) {
				d := unitSaving(b, price)
				return d, price - d
			})
			switch {
			case !ok:
				continue
			case drop && (r.Pattern[b.SlotIndex].Qty > 1 || it.Slots[it.BSlot].Pick):
				return p, nil, &Unsupported{KindMixedSave, r.ID}
			}
		}
		p.Items = append(p.Items, it)
	}
	return p, ids, nil
}

// perLine fills the benefit slot's per-line saving and balance after. Lines
// whose units cannot save are removed when that is exact (one target per
// application, not a pick slot: such an application never saves, and
// nothing else changes); drop reports that some line could not save, ok
// that some line can.
func (it *jItem) perLine(lines []rules.Line, f func(price int64) (save, after int64)) (drop, ok bool) {
	sl := &it.Slots[it.BSlot]
	var keep []int
	var save, after []int64
	for _, li := range sl.Lines {
		d, a := f(lines[li].Item.UnitPrice)
		if d > 0 {
			keep = append(keep, li)
			save, after = append(save, d), append(after, a)
		}
	}
	drop, ok = len(keep) < len(sl.Lines), len(keep) > 0
	sl.Lines, it.Save, it.After = keep, save, after
	return drop, ok
}

func benefit(b rules.Benefit) jBenefit {
	switch b.Type {
	case rules.PercentOff:
		return jBenefit{Type: "percent", BP: b.BasisPoint}
	case rules.AmountOff:
		return jBenefit{Type: "amount", Amount: b.Amount}
	case rules.UnitPrice:
		return jBenefit{Type: "unit_price", Amount: b.Amount}
	}
	return jBenefit{Type: "bundle", Amount: b.Amount}
}

// poolOrder sorts a pick slot's lines by the §3 pool order (price, then
// unit index; a line's units are contiguous, so line index breaks ties).
func poolOrder(ls []int, lines []rules.Line, desc bool) []int {
	out := slices.Clone(ls)
	sort.SliceStable(out, func(a, b int) bool {
		pa, pb := lines[out[a]].Item.UnitPrice, lines[out[b]].Item.UnitPrice
		if pa != pb {
			return (pa < pb) != desc
		}
		return out[a] < out[b]
	})
	return out
}

func unitSaving(b rules.Benefit, price int64) int64 {
	switch b.Type {
	case rules.PercentOff:
		return price * b.BasisPoint / 10000 // price ≤ 2^53, bp ≤ 10000: no overflow
	case rules.AmountOff:
		return min(b.Amount, price)
	case rules.UnitPrice:
		return max(0, price-b.Amount)
	}
	return 0
}

// present reports whether an order rule's slots can be filled with
// disjoint units: slot copies matched to units (augmenting paths).
func present(r *rules.Rule, match [][]int, lines []rules.Line) bool {
	var units []int // line per unit
	for li, l := range lines {
		for q := 0; q < l.Qty; q++ {
			units = append(units, li)
		}
	}
	var copies []int
	for j, sl := range r.Pattern {
		for q := 0; q < sl.Qty; q++ {
			copies = append(copies, j)
		}
	}
	owner := make([]int, len(units))
	for i := range owner {
		owner[i] = -1
	}
	var try func(c int, seen []bool) bool
	try = func(c int, seen []bool) bool {
		for u, li := range units {
			if seen[u] || !slices.Contains(match[copies[c]], li) {
				continue
			}
			seen[u] = true
			if owner[u] < 0 || try(owner[u], seen) {
				owner[u] = c
				return true
			}
		}
		return false
	}
	for c := range copies {
		if !try(c, make([]bool, len(units))) {
			return false
		}
	}
	return true
}
