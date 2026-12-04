package main

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"time"

	"p3/harness/solvers/bestfirst"
	"p3/harness/solvers/cpsat"
	"p3/harness/solvers/dp"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// Budgets of the work mode and caps of every mode.
const (
	workBudget   = pricing.DefaultWorkBudget // production default; also best-first
	dpWorkBudget = 200_000                   // DP transitions in the work mode
	dpMaxStates  = 250_000                   // DP memo cap (memory guard)
	bfMaxOpen    = 1_000_000                 // best-first frontier cap (memory guard)
)

// outcome is one run.
type outcome struct {
	status  string // proved | stopped | unsupported | error
	stop    string // work | deadline | memory | tie_break | unsupported kind | error text
	total   int64
	hash    string // winner fingerprint (proved runs)
	elapsed time.Duration
	c       counters
}

type counters struct {
	work, nodes, apps, states, hits, frontier int
	vars, cons, solves                        int
	priceProven                               bool
	priceMs                                   float64
	heap, rss                                 int64 // memory mode: peak live heap above baseline; CP-SAT child RSS
}

type solver interface {
	name() string
	deterministic() bool // takes part in the work mode
	run(mode string, snap *rules.Snapshot, in rules.EvalInput) outcome
}

func newSolvers(names []string) ([]solver, func()) {
	var out []solver
	var closers []func()
	for _, n := range names {
		switch n {
		case "dfs-v3":
			out = append(out, dfsSolver{"dfs-v3", pricing.SearchV3Decompose})
		case "dfs-v2":
			out = append(out, dfsSolver{"dfs-v2", pricing.SearchV2UnitClass})
		case "bestfirst":
			out = append(out, bfSolver{})
		case "dp":
			out = append(out, dpSolver{})
		case "cpsat":
			if *python == "" {
				continue
			}
			c := &cpSolver{}
			out = append(out, c)
			closers = append(closers, c.close)
		default:
			fail(fmt.Errorf("unknown solver %q", n))
		}
	}
	return out, func() {
		for _, c := range closers {
			c()
		}
	}
}

// deadline returns the Expired hook and wall budget of a mode.
func deadline(mode string) (func() bool, bool) {
	var d time.Duration
	switch mode {
	case "wall-35ms":
		d = prodBudget
	case "wall-1s", "memory":
		d = extBudget
	default:
		return nil, false
	}
	end := time.Now().Add(d)
	return func() bool { return time.Now().After(end) }, true
}

// heapSampler records the peak of live heap objects above the level at
// start, sampling every 100 µs on its own goroutine (memory mode only).
type heapSampler struct {
	stop chan struct{}
	done chan struct{}
	base uint64
	peak atomic.Uint64
}

func heapNow() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func startHeap() *heapSampler {
	runtime.GC()
	h := &heapSampler{stop: make(chan struct{}), done: make(chan struct{}), base: heapNow()}
	go func() {
		defer close(h.done)
		t := time.NewTicker(100 * time.Microsecond)
		defer t.Stop()
		for {
			if v := heapNow(); v > h.peak.Load() {
				h.peak.Store(v)
			}
			select {
			case <-h.stop:
				return
			case <-t.C:
			}
		}
	}()
	return h
}

func (h *heapSampler) end() int64 {
	if v := heapNow(); v > h.peak.Load() {
		h.peak.Store(v)
	}
	close(h.stop)
	<-h.done
	return int64(h.peak.Load()) - int64(h.base)
}

func fingerprint(total int64, applied func(func(id string, n int, slots [][]int))) string {
	h := fnv.New64a()
	fmt.Fprint(h, total)
	applied(func(id string, n int, slots [][]int) { fmt.Fprintf(h, "|%s×%d%v", id, n, slots) })
	return fmt.Sprintf("%016x", h.Sum64())
}

func pricingHash(r *pricing.Result) string {
	return fingerprint(r.Total, func(f func(string, int, [][]int)) {
		for _, a := range r.Applied {
			f(a.RuleID, a.Count, a.Slots)
		}
	})
}

func budgetStop(err error) string {
	var be *pricing.BudgetError
	if errors.As(err, &be) {
		return be.Stop
	}
	return "error: " + err.Error()
}

// ---- depth-first: production (search version 3) and v2 ---------------------------
//
// dfs-v2 is the same search as best-first (version 2, same bounds and
// budgets) with depth-first traversal: the pair isolates the search order.

type dfsSolver struct {
	label   string
	version int
}

func (d dfsSolver) name() string      { return d.label }
func (dfsSolver) deterministic() bool { return true }

func (d dfsSolver) run(mode string, snap *rules.Snapshot, in rules.EvalInput) outcome {
	opt := pricing.Options{SearchVersion: d.version}
	if mode == "wall-1s" || mode == "memory" {
		opt.WorkBudget = math.MaxInt
	}
	var h *heapSampler
	if mode == "memory" {
		h = startHeap()
	}
	exp, _ := deadline(mode)
	opt.Expired = exp
	start := time.Now()
	res, err := pricing.Price(pricing.Request{Rules: snap, Input: in}, opt)
	o := outcome{elapsed: time.Since(start)}
	if h != nil {
		o.c.heap = h.end()
	}
	if err != nil {
		o.status, o.stop = "stopped", budgetStop(err)
		var be *pricing.BudgetError
		if errors.As(err, &be) {
			o.c.work = be.Work
		}
		return o
	}
	o.status, o.total, o.hash = "proved", res.Total, pricingHash(res)
	o.c.work, o.c.nodes, o.c.apps = res.Stats.Work, res.Stats.Nodes, res.Stats.Apps
	return o
}

// ---- best-first (search version 2, production bounds) -----------------------------

type bfSolver struct{}

func (bfSolver) name() string        { return "bestfirst" }
func (bfSolver) deterministic() bool { return true }

func (bfSolver) run(mode string, snap *rules.Snapshot, in rules.EvalInput) outcome {
	opt := pricing.Options{SearchVersion: pricing.SearchV2UnitClass}
	if mode == "wall-1s" || mode == "memory" {
		opt.WorkBudget = math.MaxInt
	}
	var h *heapSampler
	if mode == "memory" {
		h = startHeap()
	}
	exp, _ := deadline(mode)
	opt.Expired = exp
	start := time.Now()
	res, st, err := bestfirst.Solve(pricing.Request{Rules: snap, Input: in}, bestfirst.Options{Pricing: opt, MaxFrontier: bfMaxOpen})
	o := outcome{elapsed: time.Since(start)}
	if h != nil {
		o.c.heap = h.end()
	}
	o.c.frontier, o.c.nodes = st.PeakFrontier, st.Expanded
	switch {
	case errors.Is(err, pricing.ErrFrontier):
		o.status, o.stop = "stopped", "memory"
	case err != nil:
		o.status, o.stop = "stopped", budgetStop(err)
	default:
		o.status, o.total, o.hash = "proved", res.Total, pricingHash(res)
		o.c.work, o.c.apps = res.Stats.Work, res.Stats.Apps
	}
	return o
}

// ---- memoized DP --------------------------------------------------------------------

type dpSolver struct{}

func (dpSolver) name() string        { return "dp" }
func (dpSolver) deterministic() bool { return true }

func (dpSolver) run(mode string, snap *rules.Snapshot, in rules.EvalInput) outcome {
	opt := dp.Options{MaxStates: dpMaxStates}
	if mode == "work" {
		opt.WorkBudget = dpWorkBudget
	}
	var h *heapSampler
	if mode == "memory" {
		h = startHeap()
	}
	opt.Expired, _ = deadline(mode)
	start := time.Now()
	res, err := dp.Solve(snap, in, opt)
	o := outcome{elapsed: time.Since(start)}
	if h != nil {
		o.c.heap = h.end()
	}
	if res != nil {
		o.c.states, o.c.hits, o.c.work = res.Stats.States, res.Stats.Hits, res.Stats.Transitions
	}
	switch {
	case errors.Is(err, dp.ErrStateCap):
		o.status, o.stop = "stopped", "memory"
	case errors.Is(err, dp.ErrWorkBudget):
		o.status, o.stop = "stopped", "work"
	case errors.Is(err, dp.ErrDeadline):
		o.status, o.stop = "stopped", "deadline"
	case err != nil:
		o.status, o.stop = "error", "error: "+err.Error()
	default:
		o.status, o.total = "proved", res.Total
		o.hash = fingerprint(res.Total, func(f func(string, int, [][]int)) {
			for _, a := range res.Applied {
				f(a.RuleID, a.Count, a.Slots)
			}
		})
	}
	return o
}

// ---- CP-SAT ----------------------------------------------------------------------------

type cpSolver struct{ s *cpsat.Solver }

func (*cpSolver) name() string        { return "cpsat" }
func (*cpSolver) deterministic() bool { return false } // wall-clock limits only

func (c *cpSolver) child() *cpsat.Solver {
	if c.s == nil {
		s, err := cpsat.Start(*python, "harness/solvers/cpsat/model.py")
		if err != nil {
			fail(fmt.Errorf("cpsat: %w (run scripts/cpsat-setup.sh)", err))
		}
		c.s = s
	}
	return c.s
}

func (c *cpSolver) close() {
	if c.s != nil {
		c.s.Close()
		c.s = nil
	}
}

func (c *cpSolver) run(mode string, snap *rules.Snapshot, in rules.EvalInput) outcome {
	limit := prodBudget
	if mode != "wall-35ms" {
		limit = extBudget
	}
	if mode == "memory" {
		c.close() // a fresh child: its RSS high-water mark is this run's
	}
	s := c.child()
	start := time.Now()
	res, err := s.Solve(snap, in, cpsat.Options{Workers: *cpWorkers, TimeLimit: limit})
	o := outcome{elapsed: time.Since(start)}
	if res != nil {
		st := res.Stats
		o.c.vars, o.c.cons, o.c.solves, o.c.priceMs, o.c.priceProven = st.Vars, st.Constraints, st.Solves, st.PriceMs, res.PriceProven
		if mode == "memory" {
			o.c.rss = st.PeakRSS
		}
	}
	var u *cpsat.Unsupported
	switch {
	case errors.As(err, &u):
		o.status, o.stop = "unsupported", u.Kind
	case errors.Is(err, cpsat.ErrDeadline):
		o.status, o.stop = "stopped", "deadline"
	case err != nil:
		o.status, o.stop = "error", "error: "+err.Error()
		c.close()
	case !res.WinnerProven:
		o.status, o.stop, o.total = "stopped", "tie_break", res.Total // price proven, winner not
	default:
		o.status, o.total = "proved", res.Total
		o.hash = fingerprint(res.Total, func(f func(string, int, [][]int)) {
			for _, a := range res.Applied {
				f(a.RuleID, a.Count, a.Slots)
			}
		})
	}
	return o
}
