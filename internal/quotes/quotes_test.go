package quotes_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/catalog"
	"p3/internal/control"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

var ctx = context.Background()

var spec = generator.PricingRepresentative

// lateRule is 50% off a drink from 22:00 until midnight, local time.
const lateRule = `{"id":"LATE","name":"late","availability":{"branches":["B00"]},` +
	`"eligibility":{"time_of_day":{"from":"22:00","to":"00:00"}},` +
	`"pattern":[{"slot":"d","select":{"category":{"in":["c00"]}},"qty":1,"role":"target","pick":"any"}],` +
	`"benefit":{"type":"percent_off","slot":"d","basis_points":5000},"policy":{"priority":9,"stackable":true}}`

// rulesDoc is the representative version, optionally with extra rules and
// with only its first keep rules (keep <= 0: all).
func rulesDoc(keep int, extra ...string) []byte {
	doc := string(generator.PricingVersion(spec))
	head, body, _ := strings.Cut(doc, `"rules":[`)
	body = strings.TrimSuffix(body, "]}")
	rs := strings.Split(body, `},{"id":`)
	for i := 1; i < len(rs); i++ {
		rs[i] = `{"id":` + rs[i]
	}
	for i := 0; i < len(rs)-1; i++ {
		rs[i] += "}"
	}
	if keep > 0 && keep < len(rs) {
		rs = rs[:keep]
	}
	rs = append(rs, extra...)
	return []byte(head + `"rules":[` + strings.Join(rs, ",") + "]}")
}

type env struct {
	db    *postgres.DB
	pub   *control.Publisher
	store *quotes.Store
	svc   *quotes.Service
	facts *factsMap
	n     int
}

type factsMap struct {
	mu sync.Mutex
	m  map[string]quotes.Facts
}

type unavailableFacts struct{}

func (unavailableFacts) Facts(context.Context, string, time.Time) (quotes.Facts, bool, error) {
	return quotes.Facts{}, false, errors.New("facts unavailable")
}

func (f *factsMap) Facts(_ context.Context, id string, _ time.Time) (quotes.Facts, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.m[id]
	return x, ok, nil
}

func newEnv(t testing.TB) *env {
	t.Helper()
	db := pgtest.Open(t)
	store := quotes.NewStore(db, 0)
	fm := &factsMap{m: map[string]quotes.Facts{
		"cust-1": {Facts: &rules.CustomerFacts{VisitsThisMonth: 2}, Revision: 7},
		"cust-0": {Facts: &rules.CustomerFacts{VisitsThisMonth: 0, Segments: []string{"staff"}}, Revision: 3},
	}}
	return &env{
		db: db, store: store, facts: fm,
		pub: &control.Publisher{DB: db},
		svc: &quotes.Service{DB: db, Store: store, Facts: fm, Revocations: quotes.DBRevocations{DB: db},
			Deadline: 5 * time.Second}, // race-detector headroom; budget is the work cap
	}
}

func (e *env) publish(t testing.TB, rulesJSON, catalogJSON []byte) postgres.Active {
	t.Helper()
	e.n++
	o, err := e.pub.Publish(ctx, control.Request{PublishID: fmt.Sprintf("pub-%d", e.n), RequestedBy: "test", Rules: rulesJSON, Catalog: catalogJSON})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := e.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	return o.Active
}

func stamp(a *quotes.Pair, scope, id string, at time.Time) quotes.Stamp {
	return quotes.Stamp{CallerScope: scope, RequestID: id, RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion,
		SemanticsVersion: pricing.SemanticsV1, SearchVersion: pricing.DefaultSearchVersion, EvaluatedAt: at, WorkBudget: pricing.DefaultWorkBudget}
}

func cart(seed uint64, customer string) quotes.Request {
	in := generator.PricingInput(spec, seed)
	req := quotes.Request{Branch: in.Branch, Channel: in.Channel, CustomerID: customer}
	for _, l := range in.Lines {
		req.Lines = append(req.Lines, catalog.SKULine{SKU: l.Item.SKU, Qty: l.Qty})
	}
	return req
}

var london = generator.CatalogJSON("Europe/London")

func TestCreateRetryAndIdempotency(t *testing.T) {
	e := newEnv(t)
	e.publish(t, rulesDoc(0), london)
	a := e.store.Active()
	q1, err := e.svc.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt), cart(1, "cust-1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(q1.Row.QuoteID, "q_") || q1.Reused || q1.Result == nil || q1.Row.Total != q1.Result.Total {
		t.Fatalf("%+v", q1.Row)
	}
	if q1.Row.Gross-q1.Row.ItemDiscount-q1.Row.OrderDiscount != q1.Row.Total || q1.Row.Total >= q1.Row.Gross {
		t.Fatalf("totals %d-%d-%d=%d", q1.Row.Gross, q1.Row.ItemDiscount, q1.Row.OrderDiscount, q1.Row.Total)
	}
	// A retry, even rerouted later, returns the stored quote.
	q2, err := e.svc.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt.Add(time.Minute)), cart(1, "cust-1"))
	if err != nil || !q2.Reused || q2.Row.QuoteID != q1.Row.QuoteID || q2.Row.TraceHash != q1.Row.TraceHash || !q2.Row.EvaluatedAt.Equal(q1.Row.EvaluatedAt) {
		t.Fatalf("retry: %+v %v", q2, err)
	}
	// A provider outage must not prevent returning an already saved quote.
	outage := *e.svc
	outage.Facts = unavailableFacts{}
	q2, err = outage.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt), cart(1, "cust-1"))
	if err != nil || !q2.Reused || q2.Row.QuoteID != q1.Row.QuoteID || q2.Row.TraceHash != q1.Row.TraceHash {
		t.Fatalf("retry during facts outage: %+v %v", q2, err)
	}
	if _, err := outage.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt), cart(2, "cust-1")); !errors.Is(err, quotes.ErrIdempotency) {
		t.Fatalf("reused during facts outage: %v", err)
	}
	// Same request ID, different input.
	if _, err := e.svc.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt), cart(2, "cust-1")); !errors.Is(err, quotes.ErrIdempotency) {
		t.Fatalf("reused: %v", err)
	}
	if _, err := e.svc.Create(ctx, stamp(a, "svc-a", "r1", generator.PricingAt), cart(1, "cust-0")); !errors.Is(err, quotes.ErrIdempotency) {
		t.Fatalf("other customer: %v", err)
	}
	// The request ID is scoped to the caller.
	q3, err := e.svc.Create(ctx, stamp(a, "svc-b", "r1", generator.PricingAt), cart(1, "cust-1"))
	if err != nil || q3.Reused || q3.Row.QuoteID == q1.Row.QuoteID {
		t.Fatalf("other scope: %+v %v", q3, err)
	}
	var n int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM quotes`).Scan(&n)
	if n != 2 {
		t.Fatalf("%d rows", n)
	}
	// Unsupported versions are refused before pricing.
	bad := stamp(a, "svc-a", "r9", generator.PricingAt)
	bad.SearchVersion = 99
	if _, err := e.svc.Create(ctx, bad, cart(1, "")); !errors.Is(err, quotes.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestConcurrentDuplicates(t *testing.T) {
	e := newEnv(t)
	e.publish(t, rulesDoc(0), london)
	a := e.store.Active()
	const n = 16
	got := make([]*quotes.Quote, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = e.svc.Create(ctx, stamp(a, "svc", "dup", generator.PricingAt), cart(3, "cust-1"))
		}(i)
	}
	wg.Wait()
	inserted := 0
	for i := range got {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if !got[i].Reused {
			inserted++
		}
		if got[i].Row.QuoteID != got[0].Row.QuoteID || got[i].Row.Total != got[0].Row.Total || got[i].Row.TraceHash != got[0].Row.TraceHash {
			t.Fatalf("caller %d got %s/%d, caller 0 %s/%d", i, got[i].Row.QuoteID, got[i].Row.Total, got[0].Row.QuoteID, got[0].Row.Total)
		}
	}
	var rows int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM quotes`).Scan(&rows)
	if inserted != 1 || rows != 1 {
		t.Fatalf("inserted %d, rows %d", inserted, rows)
	}
}

// A live quote stamped with a non-resident version loads it; an unknown
// version is version-unavailable; concurrent loads coalesce.
func TestLiveVersionLoad(t *testing.T) {
	e := newEnv(t)
	v1 := e.publish(t, rulesDoc(0), london)
	e.publish(t, rulesDoc(0, lateRule), nil)

	cold := quotes.NewStore(e.db, 0)
	if _, err := cold.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	base := cold.Stats().Loads // Refresh loaded the active pair
	svc := *e.svc
	svc.Store = cold
	old := &quotes.Pair{RuleVersion: v1.RuleVersion, CatalogVersion: v1.CatalogVersion}
	q, err := svc.Create(ctx, stamp(old, "svc", "old", generator.PricingAt), cart(4, ""))
	if err != nil || q.Row.RuleVersion != v1.RuleVersion {
		t.Fatalf("%v %+v", err, q)
	}
	if s := cold.Stats(); s.Loads != base+1 {
		t.Fatalf("%+v", s)
	}
	missing := &quotes.Pair{RuleVersion: 999, CatalogVersion: v1.CatalogVersion}
	if _, err := svc.Create(ctx, stamp(missing, "svc", "x", generator.PricingAt), cart(4, "")); !errors.Is(err, quotes.ErrVersionUnavailable) {
		t.Fatalf("%v", err)
	}
	var n int
	e.db.Pool.QueryRow(ctx, `SELECT count(*) FROM quotes WHERE request_id = 'x'`).Scan(&n)
	if n != 0 {
		t.Fatal("quote stored with an unavailable version")
	}

	// Coalescing: 16 concurrent loads of one version, one load.
	fresh := quotes.NewStore(e.db, 0)
	var wg sync.WaitGroup
	snaps := make([]*rules.Snapshot, 16)
	for i := range snaps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			snaps[i], _ = fresh.Rules(ctx, v1.RuleVersion)
		}(i)
	}
	wg.Wait()
	s := fresh.Stats()
	for _, x := range snaps {
		if x == nil || x != snaps[0] {
			t.Fatal("different or missing snapshots")
		}
	}
	if s.Loads != 1 || s.Coalesced+s.CacheHits != 15 {
		t.Fatalf("%+v", s)
	}
	t.Logf("coalescing: %+v", s)
}

// The LRU holds at most 8 historical versions of each kind.
func TestLRUBound(t *testing.T) {
	e := newEnv(t)
	small := func(n int) []byte { return rulesDoc(20 + n) }
	var versions []int64
	versions = append(versions, e.publish(t, small(0), london).RuleVersion)
	for i := 1; i < 12; i++ {
		versions = append(versions, e.publish(t, small(i), nil).RuleVersion)
	}
	fresh := quotes.NewStore(e.db, 0)
	if _, err := fresh.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	base := fresh.Stats().Loads
	for _, v := range versions {
		if _, err := fresh.Rules(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	r, _ := fresh.Resident()
	s := fresh.Stats()
	if r != quotes.DefaultCapacity || s.PeakRules > quotes.DefaultCapacity || s.ActiveHits != 1 || s.Loads-base != 11 {
		t.Fatalf("resident %d, %+v", r, s)
	}
	// The most recent eight stay; the oldest was evicted and reloads.
	before := fresh.Stats().Loads
	fresh.Rules(ctx, versions[len(versions)-2])
	if fresh.Stats().Loads != before {
		t.Fatal("recent version evicted")
	}
	fresh.Rules(ctx, versions[0])
	if fresh.Stats().Loads != before+1 {
		t.Fatal("evicted version not reloaded")
	}
}

// Quoting while publishing: every quote is priced and stored with exactly
// the pair it was stamped with, and replays to the same total and hash.
func TestQuotingDuringPublishes(t *testing.T) {
	e := newEnv(t)
	e.publish(t, rulesDoc(300), london) // grows below: dropped IDs could never return
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ids []string
	var failures []error
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				a := e.store.Active()
				q, err := e.svc.Create(ctx, stamp(a, "svc", fmt.Sprintf("w%d-%d", w, i), generator.PricingAt), cart(uint64(100+i), "cust-1"))
				mu.Lock()
				switch {
				case errors.Is(err, pricing.ErrSearchBudget):
				case err != nil:
					failures = append(failures, err)
				case q.Row.RuleVersion != a.RuleVersion || q.Row.CatalogVersion != a.CatalogVersion:
					failures = append(failures, fmt.Errorf("stamped %d/%d, stored %d/%d", a.RuleVersion, a.CatalogVersion, q.Row.RuleVersion, q.Row.CatalogVersion))
				default:
					ids = append(ids, q.Row.QuoteID)
				}
				mu.Unlock()
			}
		}(w)
	}
	for i := 0; i < 4; i++ {
		if i%2 == 0 {
			e.publish(t, rulesDoc(400+i*50), nil)
		} else {
			e.publish(t, nil, generator.CatalogJSON([]string{"UTC", "Asia/Tokyo"}[i/2]))
		}
	}
	close(stop)
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
	if len(ids) < 8 {
		t.Fatalf("only %d quotes", len(ids))
	}
	var pairs int
	e.db.Pool.QueryRow(ctx, `SELECT count(DISTINCT (rule_version, catalog_version)) FROM quotes`).Scan(&pairs)
	for _, id := range ids {
		if _, err := e.svc.Replay(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d quotes across %d version pairs, all replayed", len(ids), pairs)
}
