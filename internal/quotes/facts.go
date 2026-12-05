package quotes

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"p3/internal/postgres"
	"p3/internal/rules"
)

// FactsCache is a replica's customer facts cache (docs/database.md §6,
// Phase 5 §4). It is a FactsProvider for quotes; checkout never uses it.
//
//   - A dedicated connection, outside the pool, LISTENs on customer_changed;
//     the subscription is committed before any snapshot loads, so no change
//     committed after a load can be missed.
//   - Each snapshot is one read-only REPEATABLE READ transaction. Snapshots
//     apply in revision order: an older one is dropped; an equal-revision one
//     only adds months it loaded that the entry lacks.
//   - Visits are kept per business month. A month the entry does not cover
//     (first use, rollover) is loaded on demand: the revision does not change
//     when the month does.
//   - Every Reconcile interval (default 60 s) revisions are compared for all
//     cached customers; stale entries reload (a correction: a notification
//     was missed). Coverage keeps only the months asked for recently.
//   - While the listener is down the cache is unready and every lookup is
//     unavailable (facts_unavailable, never zero). Readiness returns after
//     resubscription and a full reconciliation.
type FactsCache struct {
	DB        *postgres.DB
	Reconcile time.Duration // default 60 s
	// LoadTimeout bounds an on-demand snapshot load on the quote path
	// (default 50 ms): past it the facts are unavailable.
	LoadTimeout time.Duration
	// Drop, if set, discards notifications for which it returns true (tests).
	Drop func(customerID string, rev int64) bool
	// Warm are customers loaded at start, after the subscription commits.
	Warm []string

	afterSnapshot func(id string) // tests: runs between snapshot and apply

	mu      sync.Mutex
	entries map[string]*factsEntry
	pending map[string]notice // coalesced refreshes: customer → newest notification
	loading map[string]notice // first loads in flight → newest notification seen meanwhile
	wake    chan struct{}
	ready   bool
	conn    *pgx.Conn
	pid     uint32 // listener backend
	m       cacheMetrics
}

type factsEntry struct {
	rev      int64
	segments []string
	visits   map[time.Time]int64
	used     map[time.Time]time.Time // month → last asked for
	claims   map[string][]time.Time
	loadedAt time.Time
}

type notice struct {
	rev int64
	at  time.Time // the change's commit time (from the payload)
}

type cacheMetrics struct {
	notifyLag   []time.Duration // change commit → refreshed entry applied
	snapshotAge []time.Duration // age of the entry served
	corrections int             // reconciliation found a stale entry
	dropped     int
}

// CacheStats are the cache's measurements since start.
type CacheStats struct {
	NotifyLag, SnapshotAge []time.Duration
	Corrections, Dropped   int
	Ready                  bool
	Entries                int
}

const (
	defaultReconcile   = 60 * time.Second
	defaultLoadTimeout = 50 * time.Millisecond
	monthIdle          = 45 * 24 * time.Hour // coverage kept this long after last use
	metricCap          = 100_000
)

// Start subscribes, then serves; it returns once the first subscription is
// committed. The cache runs until ctx ends.
func (c *FactsCache) Start(ctx context.Context) error {
	c.mu.Lock()
	c.entries, c.pending, c.loading, c.wake = map[string]*factsEntry{}, map[string]notice{}, map[string]notice{}, make(chan struct{}, 1)
	c.mu.Unlock()
	if err := c.subscribe(ctx); err != nil {
		return err
	}
	go c.listen(ctx) // notifications during the warm load queue refreshes
	for _, id := range c.Warm {
		if err := c.load(ctx, id, nil, notice{}); err != nil {
			return err
		}
	}
	c.setReady(true)
	go c.refresher(ctx)
	go c.reconciler(ctx)
	return nil
}

// Ready reports whether lookups are being served.
func (c *FactsCache) Ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready
}

func (c *FactsCache) setReady(v bool) {
	c.mu.Lock()
	c.ready = v
	c.mu.Unlock()
}

func (c *FactsCache) subscribe(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, c.DB.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `LISTEN customer_changed`); err != nil { // autocommit: committed on return
		conn.Close(ctx)
		return err
	}
	c.mu.Lock()
	c.conn, c.pid = conn, conn.PgConn().PID()
	c.mu.Unlock()
	return nil
}

// KillListener terminates the listener's backend from another session
// (tests: a server-side disconnect).
func (c *FactsCache) KillListener(ctx context.Context) error {
	c.mu.Lock()
	pid := c.pid
	c.mu.Unlock()
	_, err := c.DB.Pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, int64(pid))
	return err
}

func (c *FactsCache) listen(ctx context.Context) {
	for ctx.Err() == nil {
		c.mu.Lock()
		conn := c.conn
		c.mu.Unlock()
		n, err := conn.WaitForNotification(ctx)
		if err == nil {
			c.notified(n.Payload)
			continue
		}
		if ctx.Err() != nil {
			conn.Close(context.Background()) //nolint:errcheck
			return
		}
		// Disconnected: unready until resubscribed and reconciled.
		c.setReady(false)
		conn.Close(context.Background()) //nolint:errcheck
		for backoff := 50 * time.Millisecond; ctx.Err() == nil; backoff = min(2*backoff, 2*time.Second) {
			if c.subscribe(ctx) == nil && c.reconcile(ctx) == nil {
				c.setReady(true)
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
		}
	}
}

func parsePayload(p string) (id string, rev int64, at time.Time, ok bool) {
	i := strings.LastIndexByte(p, ':')
	if i < 0 {
		return
	}
	us, err := strconv.ParseInt(p[i+1:], 10, 64)
	if err != nil {
		return
	}
	j := strings.LastIndexByte(p[:i], ':')
	if j < 0 {
		return
	}
	if rev, err = strconv.ParseInt(p[j+1:i], 10, 64); err != nil {
		return
	}
	return p[:j], rev, time.UnixMicro(us), true
}

func (c *FactsCache) notified(payload string) {
	id, rev, at, ok := parsePayload(payload)
	if !ok {
		return
	}
	if c.Drop != nil && c.Drop(id, rev) {
		c.mu.Lock()
		c.m.dropped++
		c.mu.Unlock()
		return
	}
	n := notice{rev, at}
	c.mu.Lock()
	if l, ok := c.loading[id]; ok { // first load in flight: re-check when it lands
		if rev > l.rev {
			c.loading[id] = n
		}
		c.mu.Unlock()
		return
	}
	e := c.entries[id]
	if e == nil || e.rev >= rev { // not cached, or already as new
		c.mu.Unlock()
		return
	}
	if rev > c.pending[id].rev {
		c.pending[id] = n
	}
	c.mu.Unlock()
	c.nudge()
}

func (c *FactsCache) nudge() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// refresher reloads notified customers; many notifications for one
// customer before it runs become one load.
func (c *FactsCache) refresher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		c.mu.Lock()
		ids := make([]string, 0, len(c.pending))
		for id := range c.pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		ns := make([]notice, len(ids))
		for i, id := range ids {
			ns[i] = c.pending[id]
		}
		clear(c.pending)
		c.mu.Unlock()
		for i, id := range ids {
			c.load(ctx, id, nil, ns[i]) //nolint:errcheck // a failed refresh is retried by reconciliation
		}
	}
}

func (c *FactsCache) reconciler(ctx context.Context) {
	t := time.NewTicker(cmp(c.Reconcile, defaultReconcile))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.reconcile(ctx) //nolint:errcheck // next tick retries
		}
	}
}

// reconcile compares every cached revision with PostgreSQL, reloads stale
// entries, and trims month coverage nobody asked for recently.
func (c *FactsCache) reconcile(ctx context.Context) error {
	now := time.Now()
	c.mu.Lock()
	ids := make([]string, 0, len(c.entries))
	revs := map[string]int64{}
	for id, e := range c.entries {
		ids = append(ids, id)
		revs[id] = e.rev
		for m, used := range e.used {
			if now.Sub(used) > monthIdle {
				delete(e.used, m)
				delete(e.visits, m)
			}
		}
	}
	c.mu.Unlock()
	slices.Sort(ids)
	for start := 0; start < len(ids); start += 1000 {
		batch := ids[start:min(len(ids), start+1000)]
		cur, err := c.DB.Revisions(ctx, batch)
		if err != nil {
			return err
		}
		for _, id := range batch {
			if cur[id] != revs[id] {
				c.mu.Lock()
				c.m.corrections++
				c.mu.Unlock()
				if err := c.load(ctx, id, nil, notice{}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// load takes a snapshot of id covering its cached months plus extra and
// applies it in revision order. n is the notification that caused it (zero
// for on-demand loads and reconciliation).
func (c *FactsCache) load(ctx context.Context, id string, extra []time.Time, n notice) error {
	c.mu.Lock()
	var months []time.Time
	e := c.entries[id]
	if e != nil {
		for m := range e.visits {
			months = append(months, m)
		}
	} else if _, ok := c.loading[id]; !ok {
		c.loading[id] = notice{}
	}
	c.mu.Unlock()
	for _, m := range extra {
		if !slices.Contains(months, m) {
			months = append(months, m)
		}
	}
	slices.SortFunc(months, time.Time.Compare)
	now := time.Now()
	s, err := c.DB.CustomerSnapshot(ctx, id, months, now)
	if c.afterSnapshot != nil {
		c.afterSnapshot(id)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	missed, first := c.loading[id], e == nil
	if first {
		delete(c.loading, id)
	}
	if err != nil {
		return err
	}
	c.apply(id, s, n, now)
	if e := c.entries[id]; first && missed.rev > e.rev { // changed while the first load ran
		c.pending[id] = missed
		c.nudge()
	}
	return nil
}

// apply installs snapshot s in revision order (c.mu held).
func (c *FactsCache) apply(id string, s postgres.Facts, n notice, now time.Time) {
	e := c.entries[id]
	if e == nil {
		e = &factsEntry{rev: -1, used: map[time.Time]time.Time{}}
		c.entries[id] = e
	}
	switch {
	case s.Revision < e.rev:
		return // older than what is cached: never overwrite
	case s.Revision == e.rev:
		for m, v := range s.Visits { // equal revision: only add months
			if _, ok := e.visits[m]; !ok {
				e.visits[m] = v
			}
		}
		return
	}
	if !n.at.IsZero() && s.Revision >= n.rev && len(c.m.notifyLag) < metricCap {
		c.m.notifyLag = append(c.m.notifyLag, time.Since(n.at))
	}
	e.rev, e.segments, e.visits, e.claims, e.loadedAt = s.Revision, s.Segments, s.Visits, s.Claims, now
}

// Facts serves id's facts with month's visits (FactsProvider). Unready,
// unknown or failed: ok = false.
func (c *FactsCache) Facts(ctx context.Context, id string, month time.Time) (Facts, bool, error) {
	if !c.Ready() {
		return Facts{}, false, nil
	}
	f, ok := c.lookup(id, month)
	if ok {
		return f, true, nil
	}
	lctx, cancel := context.WithTimeout(ctx, cmp(c.LoadTimeout, defaultLoadTimeout))
	defer cancel()
	if err := c.load(lctx, id, []time.Time{month}, notice{}); err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return Facts{}, false, ctx.Err()
		}
		return Facts{}, false, nil // unavailable, not an error: the quote marks facts_unavailable
	}
	f, ok = c.lookup(id, month)
	return f, ok, nil
}

func (c *FactsCache) lookup(id string, month time.Time) (Facts, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[id]
	if e == nil {
		return Facts{}, false
	}
	n, ok := e.visits[month]
	if !ok {
		return Facts{}, false
	}
	now := time.Now()
	e.used[month] = now
	if len(c.m.snapshotAge) < metricCap {
		c.m.snapshotAge = append(c.m.snapshotAge, now.Sub(e.loadedAt))
	}
	// The entry's slices are replaced, never mutated, on refresh: sharing
	// them is safe.
	return Facts{Facts: &rules.CustomerFacts{VisitsThisMonth: n, Segments: e.segments, Redemptions: e.claims}, Revision: e.rev}, true
}

// Stats returns a copy of the measurements.
func (c *FactsCache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{NotifyLag: slices.Clone(c.m.notifyLag), SnapshotAge: slices.Clone(c.m.snapshotAge),
		Corrections: c.m.corrections, Dropped: c.m.dropped, Ready: c.ready, Entries: len(c.entries)}
}
