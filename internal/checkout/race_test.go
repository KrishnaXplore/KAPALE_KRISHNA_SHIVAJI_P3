package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"p3/internal/checkout"
	"p3/internal/postgres"
	"p3/internal/quotes"
)

type raceStats struct {
	ok, changed, retries        int
	lockWait, poolWait, e2e     []time.Duration
	gateWait, revWait           []time.Duration
	unrelatedLock, unrelatedE2E []time.Duration
	unrelatedPool               []time.Duration
}

func pct(xs []time.Duration) string {
	if len(xs) == 0 {
		return "n/a"
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	at := func(q int) time.Duration { return s[min(len(s)-1, len(s)*q/100)].Round(time.Microsecond) }
	return fmt.Sprintf("p50 %v p95 %v max %v", at(50), at(95), s[len(s)-1].Round(time.Microsecond))
}

// redeemUntilFinal retries transient failures (retry_later) with the same
// key until the operation has a final outcome.
func redeemUntilFinal(t *testing.T, in *instance, key string, q *postgres.QuoteRow, retries *int, mu *sync.Mutex) (*checkout.Result, time.Duration) {
	for {
		start := time.Now()
		r, err := in.co.Redeem(ctx, app, key, checkout.RedeemRequest{QuoteID: q.QuoteID, CustomerID: q.CustomerID})
		if errors.Is(err, checkout.ErrRetryLater) {
			mu.Lock()
			*retries++
			mu.Unlock()
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", key, err)
			return nil, 0
		}
		return r, time.Since(start)
	}
}

// 200 concurrent redeems of 200 quotes for one customer, split across two
// service instances, while a publish and a revocation run and unrelated
// customers redeem: exactly `limit` promoted orders with one claim and one
// visit each; every other attempt gets limit_used and writes nothing.
func race(t *testing.T, sku, limitKey string, limit int) {
	e := newEnv(t)
	b := e.newInstance(nil)
	const n = 200
	qs := make([]*postgres.QuoteRow, n)
	for i := range qs {
		qs[i] = e.quote(e.instance, "c1", time.Time{}, sku)
	}
	unrelated := make([]*postgres.QuoteRow, 40)
	for i := range unrelated {
		unrelated[i] = e.quote(e.instance, fmt.Sprintf("u%d", i), time.Time{}, sku)
	}

	var mu sync.Mutex
	var st raceStats
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, q := range qs {
		wg.Add(1)
		go func(i int, q *postgres.QuoteRow) {
			defer wg.Done()
			<-start
			in := e.instance
			if i%2 == 1 {
				in = b
			}
			r, d := redeemUntilFinal(t, in, fmt.Sprintf("race-%d", i), q, &st.retries, &mu)
			if r == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			st.lockWait = append(st.lockWait, r.Timing.CustomerLock)
			st.poolWait = append(st.poolWait, r.Timing.PoolWait)
			st.gateWait = append(st.gateWait, r.Timing.GateWait)
			st.revWait = append(st.revWait, r.Timing.RevocationWait)
			st.e2e = append(st.e2e, d)
			switch {
			case r.Response.Status == 200:
				st.ok++
			case r.Response.Code == "price_changed" && r.Response.Reason == "limit_used":
				st.changed++
			default:
				t.Errorf("race-%d: %+v", i, r.Response)
			}
		}(i, q)
	}
	for i, q := range unrelated {
		wg.Add(1)
		go func(i int, q *postgres.QuoteRow) {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i) * 2 * time.Millisecond)
			r, d := redeemUntilFinal(t, b, fmt.Sprintf("other-%d", i), q, &st.retries, &mu)
			if r == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Response.Status != 200 {
				t.Errorf("unrelated customer u%d: %+v", i, r.Response)
			}
			st.unrelatedLock = append(st.unrelatedLock, r.Timing.CustomerLock)
			st.unrelatedPool = append(st.unrelatedPool, r.Timing.PoolWait)
			st.revWait = append(st.revWait, r.Timing.RevocationWait)
			st.unrelatedE2E = append(st.unrelatedE2E, d)
		}(i, q)
	}
	var revokeWait time.Duration
	wg.Add(2)
	go func() { // a publish during the race
		defer wg.Done()
		<-start
		time.Sleep(20 * time.Millisecond)
		e.publish("", catalogDoc+" ")
	}()
	go func() { // an unrelated revocation during the race
		defer wg.Done()
		<-start
		time.Sleep(30 * time.Millisecond)
		w, err := e.db.RevokeLocked(ctx, "REV", "ops", "race")
		if err != nil {
			t.Error(err)
		}
		revokeWait = w
	}()
	t0 := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(t0)

	if st.ok != limit || st.changed != n-limit {
		t.Fatalf("%d promoted orders, %d limit_used (want %d and %d)", st.ok, st.changed, limit, n-limit)
	}
	if got := e.count(`SELECT count(*) FROM redemption_events WHERE customer_id = 'c1' AND limit_key = $1`, limitKey); got != limit {
		t.Fatalf("%d claims", got)
	}
	if got := e.count(`SELECT count(*) FROM orders WHERE customer_id = 'c1'`); got != limit {
		t.Fatalf("%d orders", got)
	}
	if got := e.count(`SELECT coalesce(sum(count), 0) FROM customer_visits WHERE customer_id = 'c1'`); got != limit {
		t.Fatalf("%d visits", got)
	}
	if got := e.count(`SELECT revision FROM customers WHERE customer_id = 'c1'`); got != limit {
		t.Fatalf("revision %d", got)
	}
	t.Logf("limit %d: %d promoted, %d limit_used, %d transient retries (same keys), %v total, revocation lock wait %v",
		limit, st.ok, st.changed, st.retries, elapsed.Round(time.Millisecond), revokeWait.Round(time.Microsecond))
	t.Logf("  contended customer: in-process wait %s; db lock wait %s; pool wait %s; end to end %s", pct(st.gateWait), pct(st.lockWait), pct(st.poolWait), pct(st.e2e))
	t.Logf("  unrelated customers: lock wait %s; pool wait %s; end to end %s", pct(st.unrelatedLock), pct(st.unrelatedPool), pct(st.unrelatedE2E))
	t.Logf("  checkouts' shared revocation-lock wait (delay a revocation causes) %s", pct(st.revWait))
}

func TestRaceLimitOne(t *testing.T) { race(t, "burger", "LIM1", 1) }
func TestRaceLimitTwo(t *testing.T) { race(t, "shake", "LIM2", 2) }

// One quote, two keys, concurrently: one order; both requests (same
// principal) get it.
func TestSameQuoteTwoKeys(t *testing.T) {
	e := newEnv(t)
	b := e.newInstance(nil)
	q := e.quote(e.instance, "c1", time.Time{}, "burger", "cola")
	var wg sync.WaitGroup
	res := make([]*checkout.Result, 2)
	for i, in := range []*instance{e.instance, b} {
		wg.Add(1)
		go func(i int, in *instance) {
			defer wg.Done()
			res[i] = e.redeem(in, app, fmt.Sprintf("key-%d", i), q)
		}(i, in)
	}
	wg.Wait()
	for i, r := range res {
		if r.Response.Status != 200 || r.Response.Order.OrderID != res[0].Response.Order.OrderID {
			t.Fatalf("request %d: %+v", i, r.Response)
		}
	}
	if e.count(`SELECT count(*) FROM orders`) != 1 || e.count(`SELECT count(*) FROM redemption_events`) != 2 {
		t.Fatal("two orders or claims for one quote")
	}
}

// Lock and statement timeouts roll back with nothing written; a retry with
// the same key then succeeds.
func TestTimeouts(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name     string
		settings map[string]string
	}{
		{"lock_timeout", map[string]string{"lock_timeout": "200ms"}},
		{"statement_timeout", map[string]string{"lock_timeout": "0", "statement_timeout": "200ms"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := e.newInstance(c.settings)
			cust := "t-" + c.name
			q := e.quote(e.instance, cust, time.Time{}, "burger")
			hold, err := e.db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			hold.Exec(ctx, `INSERT INTO customers (customer_id) VALUES ($1) ON CONFLICT DO NOTHING`, cust)
			hold.Exec(ctx, `SELECT 1 FROM customers WHERE customer_id = $1 FOR UPDATE`, cust)
			_, err = in.co.Redeem(ctx, app, "to-"+c.name, checkout.RedeemRequest{QuoteID: q.QuoteID, CustomerID: cust})
			hold.Rollback(ctx)
			if !errors.Is(err, checkout.ErrRetryLater) {
				t.Fatalf("%v", err)
			}
			if e.count(`SELECT count(*) FROM orders WHERE quote_id = $1`, q.QuoteID)+
				e.count(`SELECT count(*) FROM operations WHERE idempotency_key = $1`, "to-"+c.name)+
				e.count(`SELECT count(*) FROM redemption_events WHERE customer_id = $1`, cust) != 0 {
				t.Fatal("partial write after a timeout")
			}
			if r := e.redeem(in, app, "to-"+c.name, q); r.Response.Status != 200 {
				t.Fatalf("retry: %+v", r.Response)
			}
		})
	}
}

// Cache under checkout load: instance b quotes through its own facts cache
// while instance a redeems for 100 customers; b's cache follows by
// notification. Reports notify lag, snapshot age and corrections.
func TestCacheUnderLoad(t *testing.T) {
	e := newEnv(t)
	b := e.newInstance(nil)
	// First loads are on the quote path; under the race detector 100 at once
	// can pass the 50 ms default, and those quotes would (correctly) be
	// priced facts_unavailable and then change at checkout.
	cache := &quotes.FactsCache{DB: b.db, LoadTimeout: 5 * time.Second}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := cache.Start(cctx); err != nil {
		t.Fatal(err)
	}
	b.quotes.Facts = cache
	const n = 100
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("cl-%d", i)
			q := e.quote(b, id, time.Time{}, "burger") // warms b's cache
			if r := e.redeem(e.instance, app, id, q); r.Response.Status != 200 {
				t.Errorf("%+v", r.Response)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ { // every entry follows its customer's redeem
		id := fmt.Sprintf("cl-%d", i)
		deadline := time.Now().Add(5 * time.Second)
		for {
			f, ok, _ := cache.Facts(ctx, id, quotes.BusinessMonth(time.Now(), londonTZ(t)))
			if ok && f.Revision == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s not refreshed", id)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	// A second quote now sees the claim: LIM1 is gone.
	if q := e.quote(b, "cl-0", time.Time{}, "burger"); q.Total != 1000 {
		t.Fatalf("cached facts missed the claim: total %d", q.Total)
	}
	s := cache.Stats()
	if len(s.NotifyLag) == 0 || s.Corrections != 0 {
		t.Fatalf("%+v", s)
	}
	t.Logf("facts cache, %d customers redeemed on another instance: notify→refresh lag %s; snapshot age at lookup %s; reconciliation corrections %d",
		n, pct(s.NotifyLag), pct(s.SnapshotAge), s.Corrections)
}

func londonTZ(t *testing.T) *time.Location {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}
