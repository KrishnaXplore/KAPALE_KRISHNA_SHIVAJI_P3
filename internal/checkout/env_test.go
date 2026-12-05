package checkout_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
	"p3/migrations"
)

var ctx = context.Background()

// Catalog: burger 1000, cola 300, fries 400, shake 500 at B1 (London).
const catalogDoc = `{"schema_version":1,"timezone":"Europe/London","items":[
 {"sku":"burger","category":"food","brand":"x","prices":[{"branch":"B1","unit_price":1000}]},
 {"sku":"cola","category":"drink","brand":"x","prices":[{"branch":"B1","unit_price":300}]},
 {"sku":"fries","category":"side","brand":"x","prices":[{"branch":"B1","unit_price":400}]},
 {"sku":"shake","category":"drink","brand":"y","prices":[{"branch":"B1","unit_price":500}]}]}`

func rule(id, sku, benefit, policy string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"availability":{"branches":["B1"]},`+
		`"pattern":[{"slot":"i","select":{"sku":{"in":[%q]}},"qty":1,"role":"target","pick":"any"}],`+
		`"benefit":%s,"policy":{%s}}`, id, id, sku, benefit, policy)
}

// Rules:
//   - LIM1: 20% off each burger, once per 30 days (applies per burger: one claim).
//   - FAM-A / FAM-B: 100 off cola / fries, one shared limit_key "FAM", once per 30 days.
//   - LIM2: 100 off a shake, twice per 30 days.
//   - REV: 50 off fries, no limit (revocation tests).
var rulesDoc = `{"schema_version":1,"rules":[` + strings.Join([]string{
	rule("LIM1", "burger", `{"type":"percent_off","slot":"i","basis_points":2000}`, `"priority":5,"customer_limit":{"count":1,"window_hours":720}`),
	strings.Replace(rule("FAM-A", "cola", `{"type":"amount_off","slot":"i","amount":100}`, `"priority":4,"stackable":true,"customer_limit":{"count":1,"window_hours":720}`), `"name"`, `"limit_key":"FAM","name"`, 1),
	strings.Replace(rule("FAM-B", "fries", `{"type":"amount_off","slot":"i","amount":100}`, `"priority":4,"stackable":true,"customer_limit":{"count":1,"window_hours":720}`), `"name"`, `"limit_key":"FAM","name"`, 1),
	rule("LIM2", "shake", `{"type":"amount_off","slot":"i","amount":100}`, `"priority":3,"customer_limit":{"count":2,"window_hours":720}`),
	rule("REV", "fries", `{"type":"amount_off","slot":"i","amount":50}`, `"priority":2,"stackable":true`),
}, ",") + `]}`

// dbFacts reads facts straight from PostgreSQL (the cache has its own tests).
type dbFacts struct{ db *postgres.DB }

func (f dbFacts) Facts(ctx context.Context, id string, month time.Time) (quotes.Facts, bool, error) {
	s, err := f.db.CustomerSnapshot(ctx, id, []time.Time{month}, time.Now())
	if err != nil {
		return quotes.Facts{}, false, err
	}
	return quotes.Facts{Facts: &rules.CustomerFacts{VisitsThisMonth: s.Visits[month], Segments: s.Segments, Redemptions: s.Claims}, Revision: s.Revision}, true, nil
}

// instance is one service instance (a simulated replica): its own pool,
// version store, quote service and checkout service.
type instance struct {
	db     *postgres.DB
	quotes *quotes.Service
	co     *checkout.Service
}

type env struct {
	t   testing.TB
	url string
	*instance
	pub *control.Publisher
	n   atomic.Int64
}

func newEnv(t testing.TB) *env {
	t.Helper()
	url := pgtest.Empty(t)
	e := &env{t: t, url: url}
	mdb, err := postgres.Open(ctx, url, 2)
	if err != nil {
		t.Fatal(err)
	}
	_, err = postgres.Migrate(ctx, mdb, migrations.FS)
	mdb.Close()
	if err != nil {
		t.Fatal(err)
	}
	e.instance = e.newInstance(nil)
	e.pub = &control.Publisher{DB: e.db}
	e.publish(rulesDoc, catalogDoc)
	return e
}

func (e *env) newInstance(settings map[string]string) *instance {
	db, err := postgres.OpenWith(ctx, e.url, 16, settings)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(db.Close)
	store := quotes.NewStore(db, 0)
	if _, err := store.Refresh(ctx); err != nil && err != postgres.ErrNoActive {
		e.t.Fatal(err)
	}
	qs := &quotes.Service{DB: db, Store: store, Facts: dbFacts{db}, Revocations: quotes.DBRevocations{DB: db}, Deadline: 5 * time.Second}
	return &instance{db: db, quotes: qs, co: &checkout.Service{DB: db, Quotes: qs, Deadline: 5 * time.Second}}
}

func (e *env) publish(rulesJSON, catalogJSON string) {
	e.t.Helper()
	req := control.Request{PublishID: fmt.Sprintf("pub-%d", e.n.Add(1)), RequestedBy: "test"}
	if rulesJSON != "" {
		req.Rules = []byte(rulesJSON)
	}
	if catalogJSON != "" {
		req.Catalog = []byte(catalogJSON)
	}
	if _, err := e.pub.Publish(ctx, req); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.quotes.Store.Refresh(ctx); err != nil {
		e.t.Fatal(err)
	}
}

var app = checkout.Principal{ID: "till-1", Scope: "app"}

// quote creates a quote for customer with SKU:qty lines, evaluated at at
// (zero: now).
func (e *env) quote(in *instance, customer string, at time.Time, lines ...string) *postgres.QuoteRow {
	e.t.Helper()
	if at.IsZero() {
		at = time.Now()
	}
	var req quotes.Request
	req.Branch, req.Channel, req.CustomerID = "B1", "app", customer
	for _, l := range lines {
		sku, qty, _ := strings.Cut(l, ":")
		n := 1
		if qty != "" {
			fmt.Sscan(qty, &n)
		}
		req.Lines = append(req.Lines, catalog.SKULine{SKU: sku, Qty: n})
	}
	a := in.quotes.Store.Active()
	q, err := in.quotes.Create(ctx, quotes.Stamp{CallerScope: app.Scope, RequestID: fmt.Sprintf("rq-%d", e.n.Add(1)),
		RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion, SemanticsVersion: pricing.SemanticsV1,
		SearchVersion: pricing.DefaultSearchVersion, EvaluatedAt: at, WorkBudget: pricing.DefaultWorkBudget}, req)
	if err != nil {
		e.t.Fatal(err)
	}
	return q.Row
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) redeem(in *instance, p checkout.Principal, key string, q *postgres.QuoteRow) *checkout.Result {
	e.t.Helper()
	r, err := in.co.Redeem(ctx, p, key, checkout.RedeemRequest{QuoteID: q.QuoteID, CustomerID: q.CustomerID})
	if err != nil {
		e.t.Fatalf("redeem %s: %v", key, err)
	}
	return r
}
