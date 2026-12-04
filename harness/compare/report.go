package main

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type run struct {
	mode, solver string
	p            *point
	seed         int
	o            outcome
}

type recorder struct {
	runs     []run
	failures []string
	proofs   map[string]map[string]string // mode|point|seed -> solver -> hash
	totals   map[string]map[string]int64
}

func newRecorder() *recorder {
	return &recorder{proofs: map[string]map[string]string{}, totals: map[string]map[string]int64{}}
}

func (r *recorder) failf(f string, a ...any) { r.failures = append(r.failures, fmt.Sprintf(f, a...)) }

// add records a run and checks it against every other solver's proof of
// the same cart: equal total and equal canonical winner. A proven price
// without a proven winner (CP-SAT) is checked on the total.
func (r *recorder) add(mode, solver string, p *point, seed int, o outcome) {
	r.runs = append(r.runs, run{mode, solver, p, seed, o})
	if o.status == "error" {
		r.failf("%s %s %s seed %d: %s", mode, solver, p.key(), seed, o.stop)
	}
	k := fmt.Sprintf("%s|%d", p.key(), seed) // modes share carts: compare across them too
	if r.proofs[k] == nil {
		r.proofs[k], r.totals[k] = map[string]string{}, map[string]int64{}
	}
	if o.status == "proved" || o.c.priceProven {
		for s, t := range r.totals[k] {
			if t != o.total {
				r.failf("%s seed %d: %s total %d, %s total %d", p.key(), seed, solver, o.total, s, t)
			}
		}
		r.totals[k][solver] = o.total
	}
	if o.status == "proved" {
		for s, h := range r.proofs[k] {
			if h != o.hash {
				r.failf("%s seed %d: %s and %s prove different winners", p.key(), seed, solver, s)
			}
		}
		r.proofs[k][solver] = o.hash
	}
}

// row is one summary line: a (mode, solver, point).
type row struct {
	mode, solver string
	p            *point
	attempts     int
	unsupported  int
	proved       int
	stops        map[string]int
	ms           []float64 // proved runs
	apps         []float64
	heap, rss    []float64
	states       []float64
	frontier     []float64
	nsPerWork    []float64
	priceMs      []float64
	vars         []float64
}

func (w *row) supported() int { return w.attempts - w.unsupported }

func (w *row) rate() float64 {
	if w.supported() == 0 {
		return math.NaN()
	}
	return float64(w.proved) / float64(w.supported())
}

func (r *recorder) summarise(ps []*point) []*row {
	idx := map[string]*row{}
	var rows []*row
	for _, x := range r.runs {
		k := x.mode + "|" + x.solver + "|" + x.p.key()
		w := idx[k]
		if w == nil {
			w = &row{mode: x.mode, solver: x.solver, p: x.p, stops: map[string]int{}}
			idx[k] = w
			rows = append(rows, w)
		}
		o := x.o
		w.attempts++
		ms := float64(o.elapsed.Nanoseconds()) / 1e6
		switch o.status {
		case "unsupported":
			w.unsupported++
			w.stops["unsupported: "+o.stop]++
		case "proved":
			w.proved++
			w.ms = append(w.ms, ms)
			if o.c.apps > 0 {
				w.apps = append(w.apps, float64(o.c.apps))
			}
		default:
			w.stops[o.stop]++
		}
		if x.mode == "memory" {
			w.heap = append(w.heap, float64(o.c.heap))
			if o.c.rss > 0 {
				w.rss = append(w.rss, float64(o.c.rss))
			}
		}
		if o.c.states > 0 {
			w.states = append(w.states, float64(o.c.states))
		}
		if o.c.frontier > 0 {
			w.frontier = append(w.frontier, float64(o.c.frontier))
		}
		if o.c.vars > 0 {
			w.vars = append(w.vars, float64(o.c.vars))
		}
		if o.c.priceProven {
			w.priceMs = append(w.priceMs, o.c.priceMs)
		}
		// work units vs wall time, production candidate, wall-clock modes
		if x.solver == "dfs-v3" && strings.HasPrefix(x.mode, "wall") && o.c.work >= 1000 {
			w.nsPerWork = append(w.nsPerWork, float64(o.elapsed.Nanoseconds())/float64(o.c.work))
		}
	}
	return rows
}

// pct is the nearest-rank percentile (p in 0..100) of v; NaN when empty.
func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := slices.Clone(v)
	sort.Float64s(s)
	i := int(math.Ceil(p/100*float64(len(s)))) - 1
	return s[max(0, min(len(s)-1, i))]
}

func maxOf(v []float64) float64 { return pct(v, 100) }

func f(v float64, prec int) string {
	if math.IsNaN(v) {
		return ""
	}
	return strconv.FormatFloat(v, 'f', prec, 64)
}

func stops(m map[string]int) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	var out []string
	for _, k := range ks {
		out = append(out, fmt.Sprintf("%s:%d", k, m[k]))
	}
	return strings.Join(out, " ")
}

func writeRuns(path string, runs []run) error {
	fh, err := os.Create(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	w := csv.NewWriter(fh)
	w.Write([]string{"mode", "solver", "sweep", "value", "seed", "status", "stop", "total", "elapsed_us",
		"work", "nodes", "apps", "dp_states", "dp_hits", "bf_peak_frontier", "cp_vars", "cp_constraints", "cp_solves",
		"cp_price_proven", "cp_price_ms", "peak_heap_bytes", "cp_peak_rss_bytes", "winner"})
	for _, x := range runs {
		o, c := x.o, x.o.c
		w.Write([]string{x.mode, x.solver, x.p.Sweep, x.p.Value, strconv.Itoa(x.seed), o.status, o.stop,
			strconv.FormatInt(o.total, 10), strconv.FormatInt(o.elapsed.Microseconds(), 10),
			strconv.Itoa(c.work), strconv.Itoa(c.nodes), strconv.Itoa(c.apps), strconv.Itoa(c.states), strconv.Itoa(c.hits),
			strconv.Itoa(c.frontier), strconv.Itoa(c.vars), strconv.Itoa(c.cons), strconv.Itoa(c.solves),
			strconv.FormatBool(c.priceProven), f(c.priceMs, 2), strconv.FormatInt(c.heap, 10), strconv.FormatInt(c.rss, 10), o.hash})
	}
	w.Flush()
	return w.Error()
}

var summaryHeader = []string{"mode", "solver", "sweep", "value", "lines", "rules", "matches_target",
	"matches_per_line", "units_mean", "eligible_mean", "apps_mean",
	"attempts", "unsupported", "supported", "proved", "proof_rate", "p95_note", "stops",
	"proved_p50_ms", "proved_p95_ms", "proved_p99_ms", "proved_max_ms", "cp_price_p50_ms", "cp_vars_max",
	"peak_heap_mib_max", "cp_peak_rss_mib_max", "dp_states_max", "bf_frontier_max",
	"ns_per_work_p50", "ns_per_work_max"}

func writeSummary(path string, rows []*row) error {
	fh, err := os.Create(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	w := csv.NewWriter(fh)
	w.Write(summaryHeader)
	for _, x := range rows {
		note := ""
		if x.supported() > 0 && x.rate() < 0.95 {
			note = "p95 time to proof not reached within budget"
		}
		mean := func(v []float64) float64 {
			if len(v) == 0 {
				return math.NaN()
			}
			s := 0.0
			for _, a := range v {
				s += a
			}
			return s / float64(len(v))
		}
		w.Write([]string{x.mode, x.solver, x.p.Sweep, x.p.Value, strconv.Itoa(x.p.Spec.Lines), strconv.Itoa(x.p.Spec.Rules),
			strconv.Itoa(x.p.Spec.Matches), f(x.p.meta.MatchesPerLine, 2), f(x.p.meta.Units, 1), f(x.p.meta.Eligible, 1), f(mean(x.apps), 0),
			strconv.Itoa(x.attempts), strconv.Itoa(x.unsupported), strconv.Itoa(x.supported()), strconv.Itoa(x.proved),
			f(x.rate(), 3), note, stops(x.stops),
			f(pct(x.ms, 50), 3), f(pct(x.ms, 95), 3), f(pct(x.ms, 99), 3), f(maxOf(x.ms), 3), f(pct(x.priceMs, 50), 2), f(maxOf(x.vars), 0),
			f(maxOf(x.heap)/(1<<20), 3), f(maxOf(x.rss)/(1<<20), 1), f(maxOf(x.states), 0), f(maxOf(x.frontier), 0),
			f(pct(x.nsPerWork, 50), 0), f(maxOf(x.nsPerWork), 0)})
	}
	w.Flush()
	return w.Error()
}

// compareBaseline applies the §6 gate to the production solver (dfs-v3) at
// every point both runs have: a lower proof count in the deterministic work
// mode (wall-clock proof counts move with the machine's load, so they are
// reported but not gated), a p95 among proofs more than 20 % higher in
// wall-35ms, or a peak heap more than 20 % higher in the memory mode. Rises
// below 0.5 ms or 256 KiB are measurement noise and ignored.
func compareBaseline(path string, rows []*row, outPath string) (string, error) {
	fh, err := os.Open(path)
	if os.IsNotExist(err) {
		return "no baseline", os.WriteFile(outPath, []byte("no baseline at "+path+"\n"), 0o644)
	}
	if err != nil {
		return "", err
	}
	defer fh.Close()
	recs, err := csv.NewReader(fh).ReadAll()
	if err != nil {
		return "", err
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	base := map[string][]string{}
	for _, r := range recs[1:] {
		base[r[col["mode"]]+"|"+r[col["solver"]]+"|"+r[col["sweep"]]+"="+r[col["value"]]] = r
	}
	num := func(r []string, c string) float64 {
		v, err := strconv.ParseFloat(r[col[c]], 64)
		if err != nil {
			return math.NaN()
		}
		return v
	}
	var lines, regress []string
	for _, x := range rows {
		if x.solver != "dfs-v3" {
			continue
		}
		b, ok := base[x.mode+"|dfs-v3|"+x.p.key()]
		if !ok {
			continue
		}
		check := func(what string, old, now, floor float64, worse bool) {
			line := fmt.Sprintf("%-9s %-20s %-16s baseline %10.3f  now %10.3f", x.mode, x.p.key(), what, old, now)
			if worse {
				line += "  REGRESSION"
				regress = append(regress, line)
			}
			lines = append(lines, line)
		}
		switch x.mode {
		case "work":
			old := num(b, "proved")
			check("proved", old, float64(x.proved), 0, float64(x.proved) < old)
		case "wall-35ms":
			old, now := num(b, "proved_p95_ms"), pct(x.ms, 95)
			if !math.IsNaN(old) && !math.IsNaN(now) {
				check("p95 ms", old, now, 0.5, now > old*1.2 && now-old > 0.5)
			}
			check("proof rate", num(b, "proof_rate"), x.rate(), 0, false)
		case "memory":
			old, now := num(b, "peak_heap_mib_max"), maxOf(x.heap)/(1<<20)
			if !math.IsNaN(old) && !math.IsNaN(now) {
				check("peak heap MiB", old, now, 0.25, now > old*1.2 && now-old > 0.25)
			}
		}
	}
	verdict := "ok: no regression against the baseline"
	if len(regress) > 0 {
		verdict = fmt.Sprintf("regression (unconfirmed): %d check(s); repeat the run on the same machine to confirm or clear", len(regress))
	}
	body := verdict + "\n\n" + strings.Join(lines, "\n") + "\n"
	return verdict, os.WriteFile(outPath, []byte(body), 0o644)
}
