// Package quotes creates write-once quotes and replays them (docs/database.md
// §1 and §5, ALGORITHM §1 "pricing semantics version"). The version store
// keeps the active rule and catalog pair behind an atomic pointer and loads
// historical versions on demand into a bounded cache.
package quotes

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"p3/internal/catalog"
	"p3/internal/postgres"
	"p3/internal/rules"
)

// Source is where versions are loaded from (*postgres.DB).
type Source interface {
	RuleVersion(ctx context.Context, id int64) (canonical []byte, checksum string, err error)
	CatalogVersion(ctx context.Context, id int64) (canonical []byte, checksum string, err error)
	ActivePointer(ctx context.Context) (postgres.Active, error)
}

// ErrVersionUnavailable reports a stamped version that cannot be loaded.
var ErrVersionUnavailable = errors.New("quotes: version unavailable")

// Pair is a loaded active version pair.
type Pair struct {
	RuleVersion, CatalogVersion, Epoch int64
	Rules                              *rules.Snapshot
	Catalog                            *catalog.Catalog
}

// StoreStats are cache counters (cumulative) and the peak resident
// historical entries.
type StoreStats struct {
	ActiveHits, CacheHits, Loads, Coalesced int64
	PeakRules, PeakCatalogs                 int
}

// Store serves version pairs. Active() is one atomic load; a swap never
// blocks a quote that already holds its pair. Historical versions live in
// an LRU bounded to Capacity rule versions and Capacity catalog versions;
// the active pair is held outside it.
type Store struct {
	src      Source
	capacity int
	active   atomic.Pointer[Pair]

	mu      sync.Mutex
	rules   *lru[*rules.Snapshot]
	cats    *lru[*catalog.Catalog]
	loading map[string]*call
	stats   StoreStats
}

type call struct {
	done chan struct{}
	val  any
	err  error
}

// DefaultCapacity is the historical cache bound per kind (Phase 4 spec).
const DefaultCapacity = 8

// NewStore returns an empty store; capacity <= 0 means DefaultCapacity.
func NewStore(src Source, capacity int) *Store {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	return &Store{src: src, capacity: capacity, rules: newLRU[*rules.Snapshot](capacity), cats: newLRU[*catalog.Catalog](capacity), loading: map[string]*call{}}
}

// Active is the active pair (nil before the first Refresh or Activate).
func (s *Store) Active() *Pair { return s.active.Load() }

// Activate swaps in p if its epoch is newer than the current one; the pair
// it replaces becomes historical (cached). It never blocks readers.
func (s *Store) Activate(p *Pair) bool {
	for {
		cur := s.active.Load()
		if cur != nil && cur.Epoch >= p.Epoch {
			return false
		}
		if s.active.CompareAndSwap(cur, p) {
			if cur != nil {
				s.mu.Lock()
				if cur.RuleVersion != p.RuleVersion {
					s.rules.put(cur.RuleVersion, cur.Rules)
				}
				if cur.CatalogVersion != p.CatalogVersion {
					s.cats.put(cur.CatalogVersion, cur.Catalog)
				}
				s.notePeak()
				s.mu.Unlock()
			}
			return true
		}
	}
}

// Refresh reads the durable active pointer, loads the pair and activates it
// (recovery: run before admitting requests).
func (s *Store) Refresh(ctx context.Context) (*Pair, error) {
	a, err := s.src.ActivePointer(ctx)
	if err != nil {
		return nil, err
	}
	if cur := s.active.Load(); cur != nil && cur.Epoch >= a.Epoch {
		return cur, nil
	}
	r, err := s.Rules(ctx, a.RuleVersion)
	if err != nil {
		return nil, err
	}
	c, err := s.Catalog(ctx, a.CatalogVersion)
	if err != nil {
		return nil, err
	}
	p := &Pair{RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion, Epoch: a.Epoch, Rules: r, Catalog: c}
	s.Activate(p)
	s.mu.Lock() // the new active pair is held outside the cache
	s.rules.remove(a.RuleVersion)
	s.cats.remove(a.CatalogVersion)
	s.mu.Unlock()
	return s.active.Load(), nil
}

// Stats returns the counters.
func (s *Store) Stats() StoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Resident is the number of cached historical rule and catalog versions.
func (s *Store) Resident() (rulesN, catalogsN int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rules.len(), s.cats.len()
}

func (s *Store) notePeak() {
	s.stats.PeakRules = max(s.stats.PeakRules, s.rules.len())
	s.stats.PeakCatalogs = max(s.stats.PeakCatalogs, s.cats.len())
}

// Rules returns rule version v: the active one, a cached one, or loaded and
// verified (recompiled, checksum compared) from the source. Concurrent
// loads of one version share a single load.
func (s *Store) Rules(ctx context.Context, v int64) (*rules.Snapshot, error) {
	if a := s.active.Load(); a != nil && a.RuleVersion == v {
		s.mu.Lock()
		s.stats.ActiveHits++
		s.mu.Unlock()
		return a.Rules, nil
	}
	val, err := s.get(ctx, fmt.Sprintf("r%d", v),
		func() (any, bool) { return s.rules.get(v) },
		func(ctx context.Context) (any, error) {
			canon, sum, err := s.src.RuleVersion(ctx, v)
			if err != nil {
				return nil, err
			}
			snap, err := rules.Compile(canon)
			if err != nil {
				return nil, err
			}
			if snap.Checksum() != sum {
				return nil, fmt.Errorf("rule version %d: checksum %s, stored %s", v, snap.Checksum(), sum)
			}
			return snap, nil
		},
		func(x any) { s.rules.put(v, x.(*rules.Snapshot)) })
	if err != nil {
		return nil, fmt.Errorf("%w: rule version %d: %v", ErrVersionUnavailable, v, err)
	}
	return val.(*rules.Snapshot), nil
}

// Catalog returns catalog version v like Rules.
func (s *Store) Catalog(ctx context.Context, v int64) (*catalog.Catalog, error) {
	if a := s.active.Load(); a != nil && a.CatalogVersion == v {
		s.mu.Lock()
		s.stats.ActiveHits++
		s.mu.Unlock()
		return a.Catalog, nil
	}
	val, err := s.get(ctx, fmt.Sprintf("c%d", v),
		func() (any, bool) { return s.cats.get(v) },
		func(ctx context.Context) (any, error) {
			canon, sum, err := s.src.CatalogVersion(ctx, v)
			if err != nil {
				return nil, err
			}
			c, err := catalog.Decode(canon)
			if err != nil {
				return nil, err
			}
			if c.Checksum() != sum {
				return nil, fmt.Errorf("catalog version %d: checksum %s, stored %s", v, c.Checksum(), sum)
			}
			return c, nil
		},
		func(x any) { s.cats.put(v, x.(*catalog.Catalog)) })
	if err != nil {
		return nil, fmt.Errorf("%w: catalog version %d: %v", ErrVersionUnavailable, v, err)
	}
	return val.(*catalog.Catalog), nil
}

func (s *Store) get(ctx context.Context, key string, cached func() (any, bool), load func(context.Context) (any, error), put func(any)) (any, error) {
	s.mu.Lock()
	if v, ok := cached(); ok {
		s.stats.CacheHits++
		s.mu.Unlock()
		return v, nil
	}
	if c, ok := s.loading[key]; ok {
		s.stats.Coalesced++
		s.mu.Unlock()
		select {
		case <-c.done:
			return c.val, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c := &call{done: make(chan struct{})}
	s.loading[key] = c
	s.stats.Loads++
	s.mu.Unlock()

	c.val, c.err = load(ctx)

	s.mu.Lock()
	delete(s.loading, key)
	if c.err == nil {
		put(c.val)
		s.notePeak()
	}
	s.mu.Unlock()
	close(c.done)
	return c.val, c.err
}

// lru is a fixed-capacity least-recently-used map (callers hold Store.mu).
type lru[V any] struct {
	cap   int
	order *list.List // front: most recent; values are int64 keys
	items map[int64]*list.Element
	vals  map[int64]V
}

func newLRU[V any](capacity int) *lru[V] {
	return &lru[V]{cap: capacity, order: list.New(), items: map[int64]*list.Element{}, vals: map[int64]V{}}
}

func (l *lru[V]) len() int { return len(l.vals) }

func (l *lru[V]) get(k int64) (any, bool) {
	e, ok := l.items[k]
	if !ok {
		return nil, false
	}
	l.order.MoveToFront(e)
	return l.vals[k], true
}

func (l *lru[V]) put(k int64, v V) {
	if e, ok := l.items[k]; ok {
		l.order.MoveToFront(e)
		l.vals[k] = v
		return
	}
	l.items[k] = l.order.PushFront(k)
	l.vals[k] = v
	for len(l.vals) > l.cap {
		old := l.order.Back()
		ok := old.Value.(int64)
		l.order.Remove(old)
		delete(l.items, ok)
		delete(l.vals, ok)
	}
}

func (l *lru[V]) remove(k int64) {
	if e, ok := l.items[k]; ok {
		l.order.Remove(e)
		delete(l.items, k)
		delete(l.vals, k)
	}
}
