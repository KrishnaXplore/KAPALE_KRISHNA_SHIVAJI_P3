// Command compare runs the Phase 2 solver comparison (docs/phases/phase-2.md
// §5–6) on the fixed-seed corpora and writes runs.csv, summary.csv,
// complexity.md, compare.txt and the SVG charts into -out. scripts/
// compare-solvers.sh wraps it and writes env.txt.
//
// Run modes, kept separate so instrumentation never enters a latency:
//
//	work      deterministic work budgets, no clock: every Go solver runs each
//	          cart twice and must reproduce status, total and winner exactly
//	wall-35ms the production deadline, for every solver (production also
//	          keeps its default work budget, as in service)
//	wall-1s   a 1 s deadline for every solver, no work budget: scaling
//	memory    the 1 s budget again with heap sampling (Go solvers) or a
//	          fresh child per run (CP-SAT RSS high-water mark)
//
// Wherever two solvers prove the same cart, their totals and winners must be
// equal; a difference fails the run.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"p3/harness/generator"
	"p3/internal/rules"
)

var (
	out        = flag.String("out", "", "output directory")
	baseline   = flag.String("baseline", "", "baseline directory (summary.csv) for the regression gate; empty: none")
	cartsWork  = flag.Int("carts-work", 20, "carts per point, work mode")
	cartsProd  = flag.Int("carts-35ms", 40, "carts per point, wall-35ms mode")
	cartsExt   = flag.Int("carts-1s", 20, "carts per point, wall-1s mode")
	cartsMem   = flag.Int("carts-mem", 5, "carts per point, memory mode")
	python     = flag.String("cpsat-python", ".cache/cpsat-venv/bin/python", "interpreter with OR-Tools; empty skips CP-SAT")
	cpWorkers  = flag.Int("cpsat-workers", 1, "CP-SAT workers (1 matches the single-threaded Go solvers)")
	only       = flag.String("solvers", "dfs-v3,bestfirst,dp,cpsat", "solvers to run (also: dfs-v2)")
	onlyModes  = flag.String("modes", "work,wall-35ms,wall-1s,memory", "modes to run")
	onlyPoints = flag.String("points", "", "sweeps or point keys to run, comma-separated (e.g. fixture,matches=20); empty: all")
	quick      = flag.Bool("quick", false, "smoke run: two carts per point, base points only")
	prodBudget = 35 * time.Millisecond
	extBudget  = 1 * time.Second
)

// point is one sweep point (or fixture).
type point struct {
	Sweep string // lines | rules | matches | fixture
	Value string
	X     float64 // numeric sweep value (0 for fixtures)
	Spec  generator.PricingSpec
	snap  *rules.Snapshot
	meta  pointMeta
}

type pointMeta struct {
	Units, Eligible, MatchesPerLine float64 // means over the point's carts
}

func (p *point) key() string { return p.Sweep + "=" + p.Value }

func points() []*point {
	base := generator.PricingRepresentative
	var ps []*point
	add := func(sweep string, x float64, value string, spec generator.PricingSpec) {
		spec.Name = fmt.Sprintf("%s-%s", sweep, value)
		ps = append(ps, &point{Sweep: sweep, Value: value, X: x, Spec: spec})
	}
	lines, rulesN, matches := []int{5, 10, 30, 60, 100}, []int{50, 200, 500, 1000, 2000}, []int{1, 3, 10, 20}
	if *quick {
		lines, rulesN, matches = []int{30}, []int{500}, []int{1}
	}
	for _, n := range lines {
		s := base
		s.Lines = n
		add("lines", float64(n), fmt.Sprint(n), s)
	}
	for _, n := range rulesN {
		s := base
		s.Rules = n
		add("rules", float64(n), fmt.Sprint(n), s)
	}
	// 20 matches per category need 802 eligible rules, so the whole overlap
	// sweep runs at 1,000 rules (constant within the sweep).
	for _, n := range matches {
		s := base
		s.Matches, s.Rules = n, 1000
		add("matches", float64(n), fmt.Sprint(n), s)
	}
	add("fixture", 0, "dense", generator.PricingDense)
	add("fixture", 0, "adversarial", generator.PricingAdversarial)
	return ps
}

// filterPoints keeps the points whose sweep or key is listed.
func filterPoints(ps []*point, list string) []*point {
	if list == "" {
		return ps
	}
	want := strings.Split(list, ",")
	var out []*point
	for _, p := range ps {
		if slices.Contains(want, p.Sweep) || slices.Contains(want, p.key()) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		fail(fmt.Errorf("-points %q matches no point", list))
	}
	return out
}

func main() {
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "compare: -out is required")
		os.Exit(2)
	}
	if *quick {
		*cartsWork, *cartsProd, *cartsExt, *cartsMem = 2, 2, 2, 1
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fail(err)
	}
	ps := filterPoints(points(), *onlyPoints)
	for _, p := range ps {
		snap, err := rules.Compile(generator.PricingVersion(p.Spec))
		if err != nil {
			fail(fmt.Errorf("%s: %w", p.key(), err))
		}
		p.snap = snap
		p.meta = describe(p, max(*cartsWork, *cartsProd, *cartsExt, *cartsMem))
	}
	solvers, closeAll := newSolvers(strings.Split(*only, ","))
	defer closeAll()

	rec := newRecorder()
	modes := []struct {
		name  string
		carts int
	}{{"work", *cartsWork}, {"wall-35ms", *cartsProd}, {"wall-1s", *cartsExt}, {"memory", *cartsMem}}
	for _, m := range modes {
		if !slices.Contains(strings.Split(*onlyModes, ","), m.name) {
			continue
		}
		for _, p := range ps {
			start := time.Now()
			for seed := 0; seed < m.carts; seed++ {
				in := generator.PricingInput(p.Spec, uint64(seed))
				for _, s := range solvers {
					if m.name == "work" && !s.deterministic() {
						continue
					}
					o := s.run(m.name, p.snap, in)
					if m.name == "work" {
						again := s.run(m.name, p.snap, in)
						if again.status != o.status || again.stop != o.stop || again.total != o.total || again.hash != o.hash {
							rec.failf("not reproducible: %s %s seed %d: %s/%s/%d vs %s/%s/%d",
								s.name(), p.key(), seed, o.status, o.stop, o.total, again.status, again.stop, again.total)
						}
					}
					rec.add(m.name, s.name(), p, seed, o)
				}
			}
			fmt.Fprintf(os.Stderr, "compare: %-9s %-20s %3d carts  %v\n", m.name, p.key(), m.carts, time.Since(start).Round(time.Millisecond))
		}
	}
	sum := rec.summarise(ps)
	must(writeRuns(filepath.Join(*out, "runs.csv"), rec.runs))
	must(writeSummary(filepath.Join(*out, "summary.csv"), sum))
	must(writeCharts(*out, ps, sum))
	must(writeComplexity(filepath.Join(*out, "complexity.md"), ps, sum))
	verdict := "no baseline"
	if *baseline != "" {
		v, err := compareBaseline(filepath.Join(*baseline, "summary.csv"), sum, filepath.Join(*out, "compare.txt"))
		must(err)
		verdict = v
	}
	for _, f := range rec.failures {
		fmt.Fprintln(os.Stderr, "compare: FAIL:", f)
	}
	fmt.Fprintln(os.Stderr, "compare: baseline:", verdict)
	switch {
	case len(rec.failures) > 0:
		os.Exit(1)
	case strings.HasPrefix(verdict, "regression"):
		os.Exit(3)
	}
}

// describe measures the point's carts: units, eligible rules and actual
// matches per line (eligible item rules with a slot matching the line).
func describe(p *point, n int) pointMeta {
	var m pointMeta
	for seed := 0; seed < n; seed++ {
		in := generator.PricingInput(p.Spec, uint64(seed))
		ctx, err := rules.NewEvalContext(in)
		if err != nil {
			fail(err)
		}
		var units, elig, matches int
		for _, l := range in.Lines {
			units += l.Qty
		}
		for _, si := range p.snap.Candidates(in.Lines, nil) {
			if p.snap.Eligible(si, &ctx) != rules.Eligible {
				continue
			}
			elig++
			r := p.snap.Rule(si)
			for li := range in.Lines {
				for j := range r.Pattern {
					if p.snap.SlotMatches(si, j, &in.Lines[li].Item) {
						matches++
						break
					}
				}
			}
		}
		m.Units += float64(units)
		m.Eligible += float64(elig)
		m.MatchesPerLine += float64(matches) / float64(len(in.Lines))
	}
	m.Units /= float64(n)
	m.Eligible /= float64(n)
	m.MatchesPerLine /= float64(n)
	return m
}

func must(err error) {
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "compare:", err)
	os.Exit(2)
}
