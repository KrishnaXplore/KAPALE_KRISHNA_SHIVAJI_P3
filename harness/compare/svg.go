package main

import (
	"fmt"
	"html"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Charts follow the dataviz method: one y-axis, categorical slots in fixed
// order (validated light and dark), 2 px lines with 8 px markers, hairline
// grid, a legend plus direct end labels (the light-mode contrast warning is
// relieved by those labels and by summary.csv as the table view), dark
// mode selected through prefers-color-scheme, and a native tooltip on every
// marker.

var solverOrder = []string{"dfs-v3", "bestfirst", "dp", "cpsat", "dfs-v2"}

var solverLabel = map[string]string{
	"dfs-v3":    "production DFS (v3)",
	"bestfirst": "best-first",
	"dp":        "memoized DP",
	"cpsat":     "CP-SAT",
	"dfs-v2":    "DFS (v2, no decomposition)",
}

const svgStyle = `<style>
.viz{--surface:#ffffff;--text:#191919;--text2:#666666;--grid:#e6e6e6;--axis:#cccccc;
--s1:#257de0;--s2:#f47230;--s3:#00b894;--s4:#f2a600;--s5:#8e6ad8}
@media (prefers-color-scheme: dark){.viz{--surface:#191919;--text:#efefef;--text2:#9c9c9c;--grid:#2e2e2e;--axis:#444444;
--s1:#338ced;--s2:#e76624;--s3:#00a888;--s4:#d28e05;--s5:#9b7be0}}
.bg{fill:var(--surface)} text{font-family:system-ui,-apple-system,Segoe UI,sans-serif;fill:var(--text2);font-size:12px}
.title{fill:var(--text);font-size:15px;font-weight:600} .sub{font-size:12px} .lbl{fill:var(--text);font-size:12px}
.grid{stroke:var(--grid);stroke-width:1} .axis{stroke:var(--axis);stroke-width:1}
.line{fill:none;stroke-width:2;stroke-linejoin:round;stroke-linecap:round}
.dot{stroke:var(--surface);stroke-width:2} .lead{stroke:var(--axis);stroke-width:1}
</style>`

type series struct {
	solver string
	ys     []float64 // NaN: no value (gap)
	tips   []string
}

type panel struct {
	title  string
	series []series
}

type chart struct {
	title, subtitle, xLabel, yLabel string
	xs                              []string
	panels                          []panel
	logY                            bool
	yMin, yMax                      float64 // linear: fixed range; log: computed when 0
	yFmt                            func(float64) string
}

func color(solver string) string {
	for i, s := range solverOrder {
		if s == solver {
			return fmt.Sprintf("var(--s%d)", i+1)
		}
	}
	return "var(--text2)"
}

func (c chart) svg() string {
	const pw, ph, left, right, top, bottom, gap = 340.0, 230.0, 64.0, 150.0, 96.0, 52.0, 40.0
	n := len(c.panels)
	W := left + float64(n)*pw + float64(n-1)*(gap+right) + right
	H := top + ph + bottom
	lo, hi := c.yMin, c.yMax
	if c.logY {
		lo, hi = math.Inf(1), math.Inf(-1)
		for _, p := range c.panels {
			for _, s := range p.series {
				for _, y := range s.ys {
					if !math.IsNaN(y) && y > 0 {
						lo, hi = math.Min(lo, y), math.Max(hi, y)
					}
				}
			}
		}
		if math.IsInf(lo, 1) {
			lo, hi = 1, 10
		}
		lo, hi = math.Pow(10, math.Floor(math.Log10(lo))), math.Pow(10, math.Ceil(math.Log10(hi)))
		if lo == hi {
			hi *= 10
		}
	}
	yPos := func(v float64) float64 {
		if c.logY {
			return top + ph - (math.Log10(v)-math.Log10(lo))/(math.Log10(hi)-math.Log10(lo))*ph
		}
		return top + ph - (v-lo)/(hi-lo)*ph
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="viz" viewBox="0 0 %.0f %.0f" width="%.0f" height="%.0f" role="img" aria-label="%s">`, W, H, W, H, html.EscapeString(c.title))
	b.WriteString(svgStyle)
	fmt.Fprintf(&b, `<rect class="bg" width="%.0f" height="%.0f"/>`, W, H)
	fmt.Fprintf(&b, `<text class="title" x="%.0f" y="24">%s</text>`, left, html.EscapeString(c.title))
	fmt.Fprintf(&b, `<text class="sub" x="%.0f" y="42">%s</text>`, left, html.EscapeString(c.subtitle))
	// legend (always present: four series)
	lx := left
	for _, s := range solverOrder {
		if !c.has(s) {
			continue
		}
		fmt.Fprintf(&b, `<line x1="%.0f" y1="62" x2="%.0f" y2="62" stroke="%s" stroke-width="2"/><circle cx="%.0f" cy="62" r="4" fill="%s" class="dot"/>`, lx, lx+18, color(s), lx+9, color(s))
		fmt.Fprintf(&b, `<text class="lbl" x="%.0f" y="66">%s</text>`, lx+24, solverLabel[s])
		lx += 34 + 7.2*float64(len(solverLabel[s]))
	}
	// y ticks
	var ticks []float64
	if c.logY {
		for v := lo; v <= hi*1.0001; v *= 10 {
			ticks = append(ticks, v)
		}
	} else {
		for i := 0; i <= 4; i++ {
			ticks = append(ticks, lo+(hi-lo)*float64(i)/4)
		}
	}
	for pi, p := range c.panels {
		x0 := left + float64(pi)*(pw+gap+right)
		xPos := func(i int) float64 {
			if len(c.xs) == 1 {
				return x0 + pw/2
			}
			return x0 + 16 + float64(i)*(pw-32)/float64(len(c.xs)-1)
		}
		if p.title != "" {
			fmt.Fprintf(&b, `<text class="lbl" x="%.0f" y="%.0f">%s</text>`, x0, top-12, html.EscapeString(p.title))
		}
		for _, t := range ticks {
			y := yPos(t)
			fmt.Fprintf(&b, `<line class="grid" x1="%.0f" y1="%.1f" x2="%.0f" y2="%.1f"/>`, x0, y, x0+pw, y)
			fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" text-anchor="end">%s</text>`, x0-8, y+4, c.yFmt(t))
		}
		fmt.Fprintf(&b, `<line class="axis" x1="%.0f" y1="%.0f" x2="%.0f" y2="%.0f"/>`, x0, top+ph, x0+pw, top+ph)
		for i, x := range c.xs {
			fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" text-anchor="middle">%s</text>`, xPos(i), top+ph+18, html.EscapeString(x))
		}
		fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" text-anchor="middle">%s</text>`, x0+pw/2, top+ph+40, html.EscapeString(c.xLabel))
		if pi == 0 {
			fmt.Fprintf(&b, `<text x="16" y="%.0f" transform="rotate(-90 16 %.0f)" text-anchor="middle">%s</text>`, top+ph/2, top+ph/2, html.EscapeString(c.yLabel))
		}
		type end struct {
			solver string
			x, y   float64
		}
		var ends []end
		for _, s := range p.series {
			var seg []string
			flush := func() {
				if len(seg) > 1 {
					fmt.Fprintf(&b, `<polyline class="line" stroke="%s" points="%s"/>`, color(s.solver), strings.Join(seg, " "))
				}
				seg = seg[:0]
			}
			last := -1
			for i, y := range s.ys {
				if math.IsNaN(y) || (c.logY && y <= 0) {
					flush()
					continue
				}
				seg = append(seg, fmt.Sprintf("%.1f,%.1f", xPos(i), yPos(y)))
				last = i
			}
			flush()
			for i, y := range s.ys {
				if math.IsNaN(y) || (c.logY && y <= 0) {
					continue
				}
				fmt.Fprintf(&b, `<circle class="dot" cx="%.1f" cy="%.1f" r="4.5" fill="%s"><title>%s</title></circle>`,
					xPos(i), yPos(y), color(s.solver), html.EscapeString(solverLabel[s.solver]+", "+c.xs[i]+": "+s.tips[i]))
			}
			if last >= 0 {
				ends = append(ends, end{s.solver, xPos(last), yPos(s.ys[last])})
			}
		}
		// direct end labels with leader lines, spread at least 15 px apart
		sort.Slice(ends, func(i, j int) bool { return ends[i].y < ends[j].y })
		ly := make([]float64, len(ends))
		for i, e := range ends {
			ly[i] = e.y
			if i > 0 && ly[i] < ly[i-1]+15 {
				ly[i] = ly[i-1] + 15
			}
		}
		for i, e := range ends {
			lxe := x0 + pw + 14
			fmt.Fprintf(&b, `<line class="lead" x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, e.x+6, e.y, lxe-3, ly[i])
			fmt.Fprintf(&b, `<text class="lbl" x="%.1f" y="%.1f">%s</text>`, lxe, ly[i]+4, solverLabel[e.solver])
		}
	}
	b.WriteString(`</svg>`)
	return b.String()
}

func (c chart) has(solver string) bool {
	for _, p := range c.panels {
		for _, s := range p.series {
			if s.solver == solver {
				return true
			}
		}
	}
	return false
}

// writeCharts draws, per sweep, proof rate (both budgets), median time to
// proof (1 s budget) and peak memory (instrumented run).
func writeCharts(dir string, ps []*point, rows []*row) error {
	get := func(mode, solver string, p *point) *row {
		for _, r := range rows {
			if r.mode == mode && r.solver == solver && r.p == p {
				return r
			}
		}
		return nil
	}
	sweepName := map[string]string{"lines": "cart lines", "rules": "rules in the version", "matches": "eligible rules per category (≈ matches per line)"}
	for _, sw := range []string{"lines", "rules", "matches"} {
		var pts []*point
		var xs []string
		for _, p := range ps {
			if p.Sweep == sw {
				pts, xs = append(pts, p), append(xs, p.Value)
			}
		}
		if len(pts) == 0 {
			continue
		}
		build := func(mode string, val func(*row) (float64, string)) []series {
			var out []series
			for _, s := range solverOrder {
				ser := series{solver: s}
				any := false
				for _, p := range pts {
					r := get(mode, s, p)
					if r == nil {
						ser.ys, ser.tips = append(ser.ys, math.NaN()), append(ser.tips, "")
						continue
					}
					y, tip := val(r)
					any = any || !math.IsNaN(y)
					ser.ys, ser.tips = append(ser.ys, y), append(ser.tips, tip)
				}
				if any {
					out = append(out, ser)
				}
			}
			return out
		}
		rate := func(r *row) (float64, string) {
			v := r.rate() * 100
			return v, fmt.Sprintf("%d of %d supported proved (%d unsupported)", r.proved, r.supported(), r.unsupported)
		}
		base := "base: 30 lines, 500 rules, 1 rule per category; " + sweepName[sw] + " varies"
		if sw == "matches" {
			base = "base: 30 lines, 1,000 rules; " + sweepName[sw] + " varies"
		}
		charts := map[string]chart{
			"proof-rate": {title: "Proof rate by " + sweepName[sw], subtitle: base + ". Denominator: supported attempts.",
				xLabel: sweepName[sw], yLabel: "proved (%)", xs: xs, yMin: 0, yMax: 100,
				yFmt:   func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
				panels: []panel{{"35 ms budget", build("wall-35ms", rate)}, {"1 s budget", build("wall-1s", rate)}}},
			"time-to-proof": {title: "Median time to proof by " + sweepName[sw], subtitle: base + ". 1 s budget; proven carts only (see proof rate).",
				xLabel: sweepName[sw], yLabel: "time to proof (ms, log)", xs: xs, logY: true, yFmt: fmtMs,
				panels: []panel{{"", build("wall-1s", func(r *row) (float64, string) {
					return pct(r.ms, 50), fmt.Sprintf("p50 %s ms, p95 %s ms over %d proofs", f(pct(r.ms, 50), 2), f(pct(r.ms, 95), 2), r.proved)
				})}}},
			"memory": {title: "Peak memory by " + sweepName[sw], subtitle: "Go solvers: peak live heap above the pre-solve level. CP-SAT: child peak RSS incl. Python and OR-Tools.",
				xLabel: sweepName[sw], yLabel: "peak memory (MiB, log)", xs: xs, logY: true, yFmt: fmtMiB,
				panels: []panel{{"", build("memory", func(r *row) (float64, string) {
					v := maxOf(r.heap)
					if r.solver == "cpsat" {
						v = maxOf(r.rss)
					}
					v /= 1 << 20
					return v, fmt.Sprintf("max %s MiB over %d runs", f(v, 3), r.attempts)
				})}}},
		}
		for name, c := range charts {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%s.svg", sw, name)), []byte(c.svg()), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func fmtMs(v float64) string {
	switch {
	case v >= 1000:
		return fmt.Sprintf("%.0f s", v/1000)
	case v >= 1:
		return fmt.Sprintf("%.0f ms", v)
	case v >= 0.001:
		return fmt.Sprintf("%g ms", v)
	}
	return fmt.Sprintf("%.0e", v)
}

func fmtMiB(v float64) string {
	switch {
	case v >= 1024:
		return fmt.Sprintf("%.0f GiB", v/1024)
	case v >= 1:
		return fmt.Sprintf("%.0f MiB", v)
	}
	return fmt.Sprintf("%.0f KiB", v*1024)
}
