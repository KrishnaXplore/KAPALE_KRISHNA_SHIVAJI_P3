package pricing

import (
	"container/heap"
	"errors"
	"slices"
)

// Best-first branch-and-bound: a comparison solver for Phase 2 (§2), not
// used in production. It uses the production branching (item levels in
// evaluation order, the same lazy generator), the same bounds and the same
// ADR 0008 winner, and changes only the traversal: the open node with the
// smallest lower bound is expanded first (ties by push order, so the queue
// is stable and the run deterministic), under a frontier cap.
//
// A node stores its path as a persistent list of decisions (units per slot,
// shared with its parent). Expanding it replays the path from the root with
// the production apply functions, generates the children of its level,
// bounds each child, and undoes the path. A complete item assignment is
// evaluated at once (stage 3 and the order stage, as in the depth-first
// search). The search ends when the smallest open bound exceeds the
// incumbent's total: every remaining completion then costs strictly more,
// and since equal bounds are still expanded, no tie is lost.

// ErrFrontier means the best-first frontier reached its cap before the
// winner was proven (the memory guard of the comparison).
var ErrFrontier = errors.New("best-first frontier cap reached")

// BestFirstOptions configure PriceBestFirst.
type BestFirstOptions struct {
	MaxFrontier int // open nodes; 0 means 1,000,000
}

// BestFirstStats describe a best-first run.
type BestFirstStats struct {
	Expanded     int // nodes taken from the queue and expanded
	Pushed       int // nodes put on the queue
	PeakFrontier int // largest number of open nodes
	Replayed     int // decisions re-applied to rebuild node states
}

// step is one level's decision on a node's path.
type step struct {
	inc    bool
	k      int
	saving int64
	slots  [][]int
	parent *step
	depth  int // levels decided, including this one
}

type bfNode struct {
	lb   int64
	seq  int
	path *step // nil at the root
}

type bfQueue []*bfNode

func (q bfQueue) Len() int { return len(q) }
func (q bfQueue) Less(i, j int) bool {
	if q[i].lb != q[j].lb {
		return q[i].lb < q[j].lb
	}
	return q[i].seq < q[j].seq
}
func (q bfQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *bfQueue) Push(x any)   { *q = append(*q, x.(*bfNode)) }
func (q *bfQueue) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// PriceBestFirst prices like Price under search version 1 or 2 (it does
// not decompose; version 3 is treated as 2), traversing best-first.
func PriceBestFirst(req Request, opt Options, bf BestFirstOptions) (*Result, BestFirstStats, error) {
	var st BestFirstStats
	if opt.version() == SearchV3Decompose {
		opt.SearchVersion = SearchV2UnitClass
	}
	if bf.MaxFrontier <= 0 {
		bf.MaxFrontier = 1_000_000
	}
	s, err := prepare(req, opt)
	if err != nil {
		return nil, st, err
	}
	s.m.phase = "search"
	s.tune()
	if s.m.err == nil {
		s.bestFirst(bf, &st)
	}
	if s.m.err != nil {
		return nil, st, s.m.err
	}
	res, err := s.result(opt)
	return res, st, err
}

func (s *search) bestFirst(bf BestFirstOptions, st *BestFirstStats) {
	p := s.p
	L := len(p.ns) + len(p.st)
	q := &bfQueue{}
	seq := 0
	push := func(lb int64, path *step) bool {
		if lb > s.inc.total && !s.noPrune {
			s.stats.Pruned++
			return true
		}
		heap.Push(q, &bfNode{lb: lb, seq: seq, path: path})
		seq++
		st.Pushed++
		st.PeakFrontier = max(st.PeakFrontier, q.Len())
		if q.Len() > bf.MaxFrontier {
			s.m.err = ErrFrontier
			return false
		}
		return true
	}
	if L == 0 {
		s.itemsDone()
		return
	}
	if lb, ok := s.levelLB(0); ok {
		push(lb, nil)
	}
	for q.Len() > 0 && s.m.err == nil {
		n := heap.Pop(q).(*bfNode)
		if n.lb > s.inc.total && !s.noPrune {
			break // every open node costs strictly more than the incumbent
		}
		if s.m.add(1) {
			return
		}
		st.Expanded++
		s.stats.Nodes++
		path := s.replay(n.path, st)
		level := len(path)
		s.expand(level, n.path, push)
		s.unreplay(path)
	}
}

// levelLB bounds every completion of the current state at item level l.
func (s *search) levelLB(l int) (int64, bool) {
	if l < len(s.p.ns) {
		return s.nsLB(l)
	}
	return s.stLB(l - len(s.p.ns))
}

// replay applies a node's decisions from the root and returns them in
// level order.
func (s *search) replay(last *step, st *BestFirstStats) []*step {
	path := make([]*step, 0, depthOf(last))
	for x := last; x != nil; x = x.parent {
		path = append(path, x)
	}
	slices.Reverse(path)
	p := s.p
	for l, x := range path {
		s.m.add(1)
		st.Replayed++
		if l == len(p.ns) {
			s.enterST() // valid: the node was only created after it held
		}
		if !x.inc {
			continue
		}
		c, dec := s.levelRule(l)
		s.load(c, dec, x)
		if c.kind == kindNS {
			s.applyNS(c, dec, l)
		} else {
			s.applyST(c, dec)
		}
	}
	if len(path) == len(p.ns) && len(p.st) > 0 {
		s.enterST()
	}
	return path
}

func (s *search) unreplay(path []*step) {
	for l := len(path) - 1; l >= 0; l-- {
		if !path[l].inc {
			continue
		}
		c, dec := s.levelRule(l)
		if c.kind == kindNS {
			s.undoNS(c, dec, l)
		} else {
			s.undoST(c, dec)
		}
	}
}

func depthOf(x *step) int {
	if x == nil {
		return 0
	}
	return x.depth
}

func (s *search) levelRule(l int) (*cand, *decision) {
	if l < len(s.p.ns) {
		return s.p.ns[l], &s.nsDec[l]
	}
	e := l - len(s.p.ns)
	return s.p.st[e], &s.stDec[e]
}

// load puts a stored decision into the level's decision scratch.
func (s *search) load(c *cand, dec *decision, x *step) {
	if len(dec.slots) < len(c.slots) {
		dec.slots = make([][]int, len(c.slots))
	}
	for j := range c.slots {
		dec.slots[j] = append(dec.slots[j][:0], x.slots[j]...)
	}
	dec.k, dec.saving = x.k, x.saving
}

// expand generates the children of the node at item level l (state already
// replayed): skip, then every legal choice of the level's rule. Each child
// is bounded on its own state; complete item assignments are evaluated.
func (s *search) expand(l int, parent *step, push func(int64, *step) bool) {
	p := s.p
	L := len(p.ns) + len(p.st)
	c, dec := s.levelRule(l)
	child := func(x *step) bool {
		next := l + 1
		if next == L {
			if next == len(p.ns) && !s.enterST() {
				return s.m.err == nil
			}
			s.itemsDone()
			return s.m.err == nil
		}
		if next == len(p.ns) && !s.enterST() {
			return s.m.err == nil
		}
		if next < len(p.ns) {
			if s.m.add(len(p.ns) - next) {
				return false
			}
		}
		lb, ok := s.levelLB(next)
		if !ok {
			return true
		}
		return push(lb, x)
	}
	depth := depthOf(parent) + 1
	// Skip first: under ADR 0008 the includer wins ties, but the queue
	// order among equal bounds is only a traversal choice; the winner is
	// decided by better() at the leaves.
	if !child(&step{parent: parent, depth: depth}) {
		return
	}
	if !s.canInclude(c) {
		return
	}
	s.gen(c, dec, l-s.stOffset(l), func() bool {
		x := &step{inc: true, k: dec.k, saving: dec.saving, slots: make([][]int, len(c.slots)), parent: parent, depth: depth}
		for j := range c.slots {
			x.slots[j] = slices.Clone(dec.slots[j])
		}
		if c.kind == kindNS {
			s.applyNS(c, dec, l)
		} else {
			s.applyST(c, dec)
		}
		ok := child(x)
		if c.kind == kindNS {
			s.undoNS(c, dec, l)
		} else {
			s.undoST(c, dec)
		}
		return ok && s.m.err == nil
	})
}

// stOffset maps an item level to the generator's level argument (the ns
// index for ns rules, the st index for stackable ones).
func (s *search) stOffset(l int) int {
	if l < len(s.p.ns) {
		return 0
	}
	return len(s.p.ns)
}
