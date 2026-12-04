package pricing

import (
	"math"
	"slices"
)

// Lagrangian bound on what the unresolved non-stackable rules can still
// save (ALGORITHM §4 Bound).
//
// Give every unit of line li a price lam[li] >= 0. Any set of ns
// applications uses each unit at most once, so its saving is at most
//
//	sum over unheld units of lam  +  sum over rules r of T_r(lam)
//
// where T_r is the most rule r alone can gain from applications whose
// value is their saving less the lam of their units (never below 0: no
// application at all). T_r is itself relaxed: each slot takes its best
// units independently (a unit may count in two slots of the rule), and
// pick and stage-3 constraints are ignored; every relaxation only raises
// it. Rules of one exclusivity group contribute their largest term, since
// at most one of them is chosen. Every lam gives a valid bound; the
// subgradient steps in tuneLambda only tighten it. The per-unit bound of
// bounds() is the special case lam = the attribution maxima, where every
// term is 0.

// lagTerm returns T_c(lam) on the current unheld counts. If used is not
// nil it receives, per line, the units the best choice takes (for the
// subgradient).
func (s *search) lagTerm(c *cand, used []int) int64 {
	kmax := s.kmaxOf(c)
	if kmax <= 0 {
		return 0
	}
	m := len(c.slots)
	pos, left := s.lagPos[:m], s.lagLeft[:m]
	for j := range pos {
		pos[j], left[j] = 0, -1
	}
	var acc, best int64
	bestK := 0
	for k := 1; k <= kmax; k++ {
		var app int64
		for j := range c.slots {
			order, red := c.lagOrder[j], c.lagRed[j]
			for need := c.slots[j].qty; need > 0; {
				if pos[j] == len(order) {
					return best // cannot happen within kmax; defensive
				}
				li := order[pos[j]]
				if left[j] < 0 {
					left[j] = s.unheld[li]
				}
				if left[j] == 0 {
					pos[j]++
					left[j] = -1
					continue
				}
				n := min(need, left[j])
				app += int64(n) * red[pos[j]]
				left[j] -= n
				need -= n
			}
		}
		app -= c.bundleAmount()
		if app <= 0 {
			break // the slot sequences are non-increasing, so later apps gain no more
		}
		acc += app
		best, bestK = acc, k
	}
	if used != nil && bestK > 0 {
		for j := range c.slots {
			need := bestK * c.slots[j].qty
			for i := 0; need > 0 && i < len(c.lagOrder[j]); i++ {
				li := c.lagOrder[j][i]
				n := min(need, s.unheld[li])
				used[li] += n
				need -= n
			}
		}
	}
	return best
}

// kmaxOf is the most applications ns rule c can still make on unheld
// units: each slot needs qty units of its lines, each application sumQ
// distinct units of the union, and the repeat limit holds.
func (s *search) kmaxOf(c *cand) int {
	kmax := math.MaxInt
	for j := range c.slots {
		n := 0
		for _, li := range c.slots[j].lines {
			n += s.unheld[li]
		}
		kmax = min(kmax, n/c.slots[j].qty)
	}
	union := 0
	for _, li := range c.unionLines {
		union += s.unheld[li]
	}
	kmax = min(kmax, union/c.sumQ)
	if c.repeat > 0 {
		kmax = min(kmax, c.repeat)
	}
	return kmax
}

// lagUB bounds what ns rules at levels d.. can save in the current state.
func (s *search) lagUB(d int) int64 {
	p := s.p
	var ub int64
	for li, l := range p.lam {
		if p.lastNS[li] >= d {
			ub += l * int64(s.unheld[li])
		}
	}
	return ub + s.groupedTerms(d, nil)
}

// groupedTerms sums lagTerm over includable rules at levels d.., one (the
// largest) per exclusivity group. With used, the chosen rules' units are
// added to it.
func (s *search) groupedTerms(d int, used []int) int64 {
	p := s.p
	gbest, gidx := s.lagGroup, s.lagGroupIdx
	var sum int64
	for _, c := range p.ns[d:] {
		if !s.canInclude(c) {
			continue
		}
		t := s.lagTerm(c, nil)
		if c.group < 0 {
			sum += t
			if used != nil && t > 0 {
				s.lagTerm(c, used)
			}
			continue
		}
		if t > gbest[c.group] {
			gbest[c.group], gidx[c.group] = t, c.level
		}
	}
	for g, t := range gbest {
		if t > 0 {
			sum += t
			if used != nil {
				s.lagTerm(p.ns[gidx[g]], used)
			}
		}
		gbest[g] = 0
	}
	return sum
}

// lagPrepare sorts each ns rule's slot lines by reduced gain for p.lam.
func (p *problem) lagPrepare() {
	for _, c := range p.ns {
		if len(c.lagOrder) < len(c.slots) {
			c.lagOrder = make([][]int, len(c.slots))
			c.lagRed = make([][]int64, len(c.slots))
		}
		for j, sl := range c.slots {
			order := append(c.lagOrder[j][:0], sl.lines...)
			red := func(li int) int64 { return p.gain(c, j, li) - p.lam[li] }
			slices.SortStableFunc(order, func(a, b int) int {
				ra, rb := red(a), red(b)
				switch {
				case ra > rb:
					return -1
				case ra < rb:
					return 1
				}
				return a - b
			})
			vals := c.lagRed[j][:0]
			for _, li := range order {
				vals = append(vals, red(li))
			}
			c.lagOrder[j], c.lagRed[j] = order, vals
		}
	}
}

// lagIters is the number of subgradient steps tuneLambda takes.
const lagIters = 40

// tuneLambda improves lam for the root by projected subgradient steps
// (integer arithmetic), starting from the attribution maxima, and keeps
// the best. target is a known achievable ns saving (from the greedy
// incumbent) used for the step length. Each step costs len(ns) work units.
func (s *search) tuneLambda(target int64) {
	p := s.p
	if len(p.ns) < 2 {
		return
	}
	nl := len(p.lines)
	lam := append([]int64(nil), p.sufMax[0]...)
	best := append([]int64(nil), lam...)
	p.lam = lam
	p.lagPrepare()
	bestUB := s.lagUB(0)
	used := make([]int, nl)
	thetaNum, stall := int64(1024), 0
	for it := 0; it < lagIters; it++ {
		if s.m.add(len(p.ns)) {
			break
		}
		clear(used)
		var ub int64
		for li := range lam {
			if p.lastNS[li] >= 0 {
				ub += lam[li] * int64(s.unheld[li])
			}
		}
		ub += s.groupedTerms(0, used)
		if ub < bestUB {
			bestUB, stall = ub, 0
			copy(best, lam)
		} else if stall++; stall >= 4 {
			thetaNum, stall = thetaNum/2, 0
			if thetaNum == 0 {
				break
			}
		}
		var norm int64
		for li := range lam {
			if p.lastNS[li] >= 0 {
				g := int64(s.unheld[li] - used[li])
				norm += g * g
			}
		}
		gap := ub - target
		if norm == 0 || gap <= 0 {
			break
		}
		for li := range lam {
			if p.lastNS[li] < 0 {
				continue
			}
			g := int64(s.unheld[li] - used[li])
			// lam -= theta * gap / norm * g, theta = thetaNum/1024.
			lam[li] = max(0, lam[li]-mulDiv(gap, thetaNum, 1024)*g/norm)
		}
		p.lagPrepare()
	}
	copy(lam, best)
	p.lagPrepare()
}
