package checkout

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// gate lets one checkout per customer into the database per service
// instance. The others wait here, holding no pooled connection, so a burst
// for one customer cannot exhaust the pool that unrelated customers need.
// Across instances the customer row lock still serialises them; the gate
// only moves same-instance queueing out of the pool. The wait is bounded
// like lock_timeout.
type gate struct {
	mu    sync.Mutex
	slots map[string]*slot
}

type slot struct {
	ch   chan struct{} // capacity 1: the token
	refs int
}

const defaultGateWait = 2 * time.Second // matches lock_timeout (docs/database.md §2)

// enter waits for key's token; the returned func releases it.
func (g *gate) enter(ctx context.Context, key string, maxWait time.Duration) (func(), time.Duration, error) {
	g.mu.Lock()
	if g.slots == nil {
		g.slots = map[string]*slot{}
	}
	s := g.slots[key]
	if s == nil {
		s = &slot{ch: make(chan struct{}, 1)}
		g.slots[key] = s
	}
	s.refs++
	g.mu.Unlock()

	leave := func() {
		g.mu.Lock()
		s.refs--
		if s.refs == 0 {
			delete(g.slots, key)
		}
		g.mu.Unlock()
	}
	start := time.Now()
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case s.ch <- struct{}{}:
		return func() { <-s.ch; leave() }, time.Since(start), nil
	case <-timer.C:
		leave()
		return nil, time.Since(start), fmt.Errorf("%w: customer busy for %v", ErrRetryLater, maxWait)
	case <-ctx.Done():
		leave()
		return nil, time.Since(start), ctx.Err()
	}
}
