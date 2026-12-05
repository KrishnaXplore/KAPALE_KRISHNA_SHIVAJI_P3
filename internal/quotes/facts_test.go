package quotes_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/internal/quotes"
)

var jan, feb = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

// change commits what a redeem commits for the cache: a visit in month, a
// revision bump and the notification.
func change(t testing.TB, db *postgres.DB, id string, month time.Time) int64 {
	t.Helper()
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var rev int64
	if _, err := tx.Exec(ctx, `INSERT INTO customers (customer_id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_visits (customer_id, business_month, count) VALUES ($1, $2, 1)
		ON CONFLICT (customer_id, business_month) DO UPDATE SET count = customer_visits.count + 1`, id, month); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `UPDATE customers SET revision = revision + 1 WHERE customer_id = $1 RETURNING revision`, id).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('customer_changed', $1)`, postgres.NotifyPayload(id, rev, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return rev
}

func startCache(t *testing.T, db *postgres.DB, c *quotes.FactsCache) *quotes.FactsCache {
	t.Helper()
	c.DB = db
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	if err := c.Start(cctx); err != nil {
		t.Fatal(err)
	}
	return c
}

func visits(t *testing.T, c *quotes.FactsCache, id string, month time.Time) (int64, int64, bool) {
	t.Helper()
	f, ok, err := c.Facts(ctx, id, month)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return 0, 0, false
	}
	return f.Facts.VisitsThisMonth, f.Revision, true
}

// eventually polls cond for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestCacheNotifications(t *testing.T) {
	db := pgtest.Open(t)
	change(t, db, "c1", jan)
	c := startCache(t, db, &quotes.FactsCache{Warm: []string{"c1"}})
	if n, rev, ok := visits(t, c, "c1", jan); !ok || n != 1 || rev != 1 {
		t.Fatalf("warm: %d rev %d %v", n, rev, ok)
	}
	// Unknown customer: a known zero, not unavailable.
	if n, rev, ok := visits(t, c, "nobody", jan); !ok || n != 0 || rev != 0 {
		t.Fatalf("unknown customer: %d %d %v", n, rev, ok)
	}
	change(t, db, "c1", jan)
	eventually(t, "notification refresh", func() bool { n, _, _ := visits(t, c, "c1", jan); return n == 2 })
	if s := c.Stats(); len(s.NotifyLag) == 0 || s.Corrections != 0 {
		t.Fatalf("stats %+v", s)
	}
}

// A change committed while a customer's first snapshot is in flight is
// caught by the notification (the subscription precedes every load).
func TestCacheStartupNotification(t *testing.T) {
	db := pgtest.Open(t)
	change(t, db, "c1", jan)
	var once atomic.Bool
	c := &quotes.FactsCache{Warm: []string{"c1"}, Reconcile: time.Hour}
	quotes.SetAfterSnapshot(c, func(id string) {
		if once.CompareAndSwap(false, true) {
			change(t, db, id, jan)             // after the snapshot read, before it applies
			time.Sleep(100 * time.Millisecond) // the listener receives it meanwhile
		}
	})
	startCache(t, db, c)
	eventually(t, "startup change", func() bool { _, rev, _ := visits(t, c, "c1", jan); return rev == 2 })
}

// An older snapshot never overwrites a newer one; an equal revision only
// adds months.
func TestCacheStaleRevision(t *testing.T) {
	db := pgtest.Open(t)
	change(t, db, "c1", jan)
	change(t, db, "c1", jan)
	c := startCache(t, db, &quotes.FactsCache{Reconcile: time.Hour})
	if n, rev, _ := visits(t, c, "c1", jan); n != 2 || rev != 2 {
		t.Fatal("setup")
	}
	quotes.ApplySnapshot(c, "c1", postgres.Facts{Revision: 1, Visits: map[time.Time]int64{jan: 1, feb: 9}})
	if n, rev, _ := visits(t, c, "c1", jan); n != 2 || rev != 2 {
		t.Fatalf("stale snapshot applied: %d rev %d", n, rev)
	}
	quotes.ApplySnapshot(c, "c1", postgres.Facts{Revision: 2, Visits: map[time.Time]int64{jan: 7, feb: 3}})
	if n, _, _ := visits(t, c, "c1", jan); n != 2 {
		t.Fatal("equal revision overwrote a covered month")
	}
	if n, _, ok := visits(t, c, "c1", feb); !ok || n != 3 {
		t.Fatal("equal revision did not add a month")
	}
}

// Dropped notifications are corrected by reconciliation.
func TestCacheDroppedNotification(t *testing.T) {
	db := pgtest.Open(t)
	c := startCache(t, db, &quotes.FactsCache{Reconcile: 100 * time.Millisecond, Drop: func(string, int64) bool { return true }})
	visits(t, c, "c1", jan)
	change(t, db, "c1", jan)
	time.Sleep(30 * time.Millisecond)
	eventually(t, "reconciliation", func() bool { n, _, _ := visits(t, c, "c1", jan); return n == 1 })
	if s := c.Stats(); s.Dropped == 0 || s.Corrections == 0 {
		t.Fatalf("stats %+v", s)
	}
}

// A listener disconnect makes the cache unready (facts unavailable) until
// it resubscribes and reconciles; a change made meanwhile is picked up.
func TestCacheListenerRestart(t *testing.T) {
	db := pgtest.Open(t)
	c := startCache(t, db, &quotes.FactsCache{Reconcile: time.Hour})
	visits(t, c, "c1", jan)
	if err := c.KillListener(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "unready", func() bool { return !c.Ready() })
	if _, _, ok := visits(t, c, "c1", jan); c.Ready() == false && ok {
		t.Fatal("served facts while unready")
	}
	change(t, db, "c1", jan)
	eventually(t, "ready", c.Ready)
	if n, _, ok := visits(t, c, "c1", jan); !ok || n != 1 {
		t.Fatalf("after restart: %d %v", n, ok)
	}
}

// A failed load is unavailable, not zero.
func TestCacheUnavailable(t *testing.T) {
	db := pgtest.Open(t)
	c := startCache(t, db, &quotes.FactsCache{Reconcile: time.Hour, LoadTimeout: time.Nanosecond})
	if _, _, ok := visits(t, c, "c1", jan); ok {
		t.Fatal("timed-out load served as facts")
	}
}

// A new month is loaded on demand with no revision change; the covered
// month is unchanged.
func TestCacheMonthRollover(t *testing.T) {
	db := pgtest.Open(t)
	change(t, db, "c1", jan)
	c := startCache(t, db, &quotes.FactsCache{Reconcile: time.Hour})
	visits(t, c, "c1", jan)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO customer_visits (customer_id, business_month, count) VALUES ('c1', $1, 4)`, feb); err != nil {
		t.Fatal(err)
	}
	if n, rev, ok := visits(t, c, "c1", feb); !ok || n != 4 || rev != 1 {
		t.Fatalf("feb: %d rev %d %v", n, rev, ok)
	}
	if n, _, _ := visits(t, c, "c1", jan); n != 1 {
		t.Fatal("jan changed")
	}
}

// The visit month comes from the pinned catalog's timezone: at 23:30 UTC
// on 31 January it is January in London and February in Tokyo.
func TestCacheCatalogTimezones(t *testing.T) {
	e := newEnv(t)
	c := startCache(t, e.db, &quotes.FactsCache{Reconcile: time.Hour})
	e.svc.Facts = c
	change(t, e.db, "c1", jan)
	change(t, e.db, "c1", feb)
	change(t, e.db, "c1", feb)
	london := e.publish(t, rulesDoc(0), generator.CatalogJSON("Europe/London"))
	tokyo := e.publish(t, nil, generator.CatalogJSON("Asia/Tokyo"))
	at := time.Date(2026, 1, 31, 23, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		pair  postgres.Active
		month time.Time
		want  int64
	}{{london, jan, 1}, {tokyo, feb, 2}} {
		q, err := e.svc.Create(ctx, stamp(&quotes.Pair{RuleVersion: tc.pair.RuleVersion, CatalogVersion: tc.pair.CatalogVersion}, "app", "tz-"+tc.month.Month().String(), at), cart(1, "c1"))
		if err != nil {
			t.Fatal(err)
		}
		if !q.Row.BusinessMonth.Equal(tc.month) || !q.Row.FactsAvailable {
			t.Fatalf("month %v available %v", q.Row.BusinessMonth, q.Row.FactsAvailable)
		}
		f, _, _ := c.Facts(ctx, "c1", tc.month)
		if f.Facts.VisitsThisMonth != tc.want {
			t.Fatalf("%v: %d visits", tc.month, f.Facts.VisitsThisMonth)
		}
	}
}
