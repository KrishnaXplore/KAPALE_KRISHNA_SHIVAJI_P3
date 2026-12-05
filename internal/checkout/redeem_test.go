package checkout_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"p3/internal/checkout"
	"p3/internal/postgres"
	"p3/internal/quotes"
)

func TestRedeem(t *testing.T) {
	e := newEnv(t)
	// Two burgers (LIM1 applies twice), cola and fries (FAM-A and FAM-B share
	// the FAM key): one claim per key, so two claims.
	q := e.quote(e.instance, "c1", time.Time{}, "burger:2", "cola", "fries")
	if !strings.Contains(string(q.Applied), "LIM1") || !strings.Contains(string(q.Applied), "FAM-A") || !strings.Contains(string(q.Applied), "FAM-B") {
		t.Fatalf("fixture: applied %s", q.Applied)
	}
	r := e.redeem(e.instance, app, "k1", q)
	if r.Response.Status != 200 || r.Response.Order == nil || r.Response.Order.Total != q.Total || r.Replayed {
		t.Fatalf("%+v", r.Response)
	}
	var paid int64
	for _, u := range r.Response.Order.Units {
		paid += u.Paid
	}
	if paid != q.Total || len(r.Response.Order.Units) != 4 {
		t.Fatalf("units paid %d of %d (%d units)", paid, q.Total, len(r.Response.Order.Units))
	}
	if n := e.count(`SELECT count(*) FROM redemption_events WHERE customer_id = 'c1'`); n != 2 {
		t.Fatalf("%d claims, want 2 (LIM1 once, FAM once)", n)
	}
	if n := e.count(`SELECT count(*) FROM redemption_events WHERE limit_key = 'FAM' AND rule_id = 'FAM-A'`); n != 1 {
		t.Fatal("family claim not recorded under its smallest rule ID")
	}
	if e.count(`SELECT sum(count) FROM customer_visits WHERE customer_id = 'c1'`) != 1 || e.count(`SELECT revision FROM customers WHERE customer_id = 'c1'`) != 1 {
		t.Fatal("visit or revision")
	}
	if e.count(`SELECT count(*) FROM quotes WHERE quote_id = $1 AND status = 'redeemed'`, q.QuoteID) != 1 {
		t.Fatal("quote not redeemed")
	}
	// A retry returns the stored response byte for byte.
	again := e.redeem(e.instance, app, "k1", q)
	if !again.Replayed || !bytes.Equal(again.Raw, r.Raw) {
		t.Fatalf("retry: %+v", again)
	}
	// Same principal, new key: the existing order.
	k2 := e.redeem(e.instance, app, "k2", q)
	if k2.Response.Status != 200 || k2.Response.Order.OrderID != r.Response.Order.OrderID {
		t.Fatalf("new key: %+v", k2.Response)
	}
	// Another principal in the scope: already redeemed, no order details.
	other := e.redeem(e.instance, checkout.Principal{ID: "till-2", Scope: "app"}, "k1", q)
	if other.Response.Status != 409 || other.Response.Code != "quote_already_redeemed" || other.Response.Order != nil {
		t.Fatalf("other principal: %+v", other.Response)
	}
	// Reused key with different input.
	q2 := e.quote(e.instance, "c1", time.Time{}, "cola")
	if _, err := e.co.Redeem(ctx, app, "k1", checkout.RedeemRequest{QuoteID: q2.QuoteID, CustomerID: "c1"}); !errors.Is(err, checkout.ErrKeyReused) {
		t.Fatalf("reused key: %v", err)
	}
	// Wrong scope or customer: forbidden before any lock or detail.
	if _, err := e.co.Redeem(ctx, checkout.Principal{ID: "x", Scope: "kiosk"}, "k9", checkout.RedeemRequest{QuoteID: q.QuoteID, CustomerID: "c1"}); !errors.Is(err, checkout.ErrForbidden) {
		t.Fatalf("scope: %v", err)
	}
	if _, err := e.co.Redeem(ctx, app, "k9", checkout.RedeemRequest{QuoteID: q.QuoteID, CustomerID: "c2"}); !errors.Is(err, checkout.ErrForbidden) {
		t.Fatalf("customer: %v", err)
	}
	if _, err := e.co.Redeem(ctx, app, "k9", checkout.RedeemRequest{QuoteID: "q_00000000000000000000000000", CustomerID: "c1"}); !errors.Is(err, checkout.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM orders`); n != 1 {
		t.Fatalf("%d orders", n)
	}
}

// A second quote taken before the first redeem loses LIM1 at checkout:
// 409 price_changed (limit_used) with a revised quote, nothing written;
// a retry returns the same revised quote.
func TestLimitUsed(t *testing.T) {
	e := newEnv(t)
	q1 := e.quote(e.instance, "c1", time.Time{}, "burger")
	q2 := e.quote(e.instance, "c1", time.Time{}, "burger")
	if q1.Total != 800 || q2.Total != 800 {
		t.Fatalf("totals %d %d", q1.Total, q2.Total)
	}
	if r := e.redeem(e.instance, app, "a", q1); r.Response.Status != 200 {
		t.Fatalf("%+v", r.Response)
	}
	r := e.redeem(e.instance, app, "b", q2)
	if r.Response.Status != 409 || r.Response.Code != "price_changed" || r.Response.Reason != "limit_used" || r.Response.Quote == nil || r.Response.Quote.Total != 1000 {
		t.Fatalf("%+v", r.Response)
	}
	if e.count(`SELECT count(*) FROM orders`) != 1 || e.count(`SELECT count(*) FROM redemption_events`) != 1 || e.count(`SELECT sum(count) FROM customer_visits`) != 1 {
		t.Fatal("the losing redeem wrote something")
	}
	var scope string
	e.db.Pool.QueryRow(ctx, `SELECT caller_scope FROM quotes WHERE quote_id = $1`, r.Response.Quote.QuoteID).Scan(&scope)
	if !strings.HasPrefix(scope, quotes.InternalScopePrefix) {
		t.Fatalf("revised quote scope %q", scope)
	}
	again := e.redeem(e.instance, app, "b", q2)
	if !again.Replayed || again.Response.Quote.QuoteID != r.Response.Quote.QuoteID {
		t.Fatal("retry made another revised quote")
	}
	// The same key under another principal is another operation: its own
	// revised quote, never a collision.
	other := e.redeem(e.instance, checkout.Principal{ID: "till-2", Scope: "app"}, "b", q2)
	if other.Response.Quote == nil || other.Response.Quote.QuoteID == r.Response.Quote.QuoteID {
		t.Fatalf("%+v", other.Response)
	}
	// Clients cannot use the internal namespace.
	a := e.quotes.Store.Active()
	_, err := e.quotes.Create(ctx, quotes.Stamp{CallerScope: quotes.InternalScopePrefix + "checkout", RequestID: "x", RuleVersion: a.RuleVersion,
		CatalogVersion: a.CatalogVersion, SemanticsVersion: 1, SearchVersion: 3, EvaluatedAt: time.Now(), WorkBudget: 1000}, quotes.Request{Branch: "B1"})
	if !errors.Is(err, quotes.ErrReservedScope) {
		t.Fatalf("reserved scope: %v", err)
	}
}

func TestAnonymous(t *testing.T) {
	e := newEnv(t)
	q := e.quote(e.instance, "", time.Time{}, "burger", "fries")
	r, err := e.co.Redeem(ctx, app, "anon", checkout.RedeemRequest{QuoteID: q.QuoteID})
	if err != nil || r.Response.Status != 200 {
		t.Fatalf("%v %+v", err, r)
	}
	if e.count(`SELECT count(*) FROM customers`) != 0 || e.count(`SELECT count(*) FROM redemption_events`) != 0 {
		t.Fatal("anonymous checkout touched customer facts")
	}
}

// Rolling window, count 2: two claims block a third until the oldest ages
// out; then exactly one slot is free.
func TestRollingWindow(t *testing.T) {
	e := newEnv(t)
	shake := func() *postgres.QuoteRow { return e.quote(e.instance, "c1", time.Time{}, "shake") }
	q1, q2, q3 := shake(), shake(), shake() // all priced with LIM2 before any claim
	for i, q := range []*postgres.QuoteRow{q1, q2} {
		if r := e.redeem(e.instance, app, "w"+string(rune('1'+i)), q); r.Response.Status != 200 {
			t.Fatalf("claim %d: %+v", i, r.Response)
		}
	}
	if r := e.redeem(e.instance, app, "w3", q3); r.Response.Reason != "limit_used" {
		t.Fatalf("third: %+v", r.Response)
	}
	// Simulate the passage of time on the throwaway test database: the
	// oldest claim moves to just past the 720 h window, the newer to 1 h ago.
	if _, err := e.db.Pool.Exec(ctx, `ALTER TABLE redemption_events DISABLE TRIGGER redemption_events_append_only;
		UPDATE redemption_events SET redeemed_at = clock_timestamp() - interval '720 hours 1 second' WHERE event_id = (SELECT min(event_id) FROM redemption_events WHERE limit_key = 'LIM2');
		UPDATE redemption_events SET redeemed_at = clock_timestamp() - interval '1 hour' WHERE event_id = (SELECT max(event_id) FROM redemption_events WHERE limit_key = 'LIM2');
		ALTER TABLE redemption_events ENABLE TRIGGER redemption_events_append_only`); err != nil {
		t.Fatal(err)
	}
	q4, q5 := shake(), shake() // one slot free: both quote with LIM2
	if q4.Total != 400 || q5.Total != 400 {
		t.Fatalf("quotes after aging: %d %d", q4.Total, q5.Total)
	}
	if r := e.redeem(e.instance, app, "w4", q4); r.Response.Status != 200 {
		t.Fatalf("freed slot: %+v", r.Response)
	}
	if r := e.redeem(e.instance, app, "w5", q5); r.Response.Reason != "limit_used" {
		t.Fatalf("only one slot freed: %+v", r.Response)
	}
}

// Expiry is read after the locks: a quote that expires while its redeem
// waits on the customer lock gets a fresh quote at the active versions.
func TestExpiresWhileWaiting(t *testing.T) {
	e := newEnv(t)
	qs := *e.quotes
	qs.RedeemWindow = 400 * time.Millisecond
	short := &instance{db: e.db, quotes: &qs, co: e.co}
	q := e.quote(short, "c1", time.Time{}, "burger")

	hold, err := e.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec(ctx, `INSERT INTO customers (customer_id) VALUES ('c1') ON CONFLICT DO NOTHING; SELECT 1 FROM customers WHERE customer_id = 'c1' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *checkout.Result)
	go func() { done <- e.redeem(e.instance, app, "late", q) }()
	time.Sleep(time.Until(q.RedeemBy) + 100*time.Millisecond) // the quote expires while the redeem waits
	hold.Commit(ctx)
	r := <-done
	if r.Response.Status != 409 || r.Response.Code != "quote_expired" || r.Response.Quote == nil {
		t.Fatalf("%+v", r.Response)
	}
	a := e.quotes.Store.Active()
	if r.Response.Quote.RuleVersion != a.RuleVersion || r.Response.Quote.CatalogVersion != a.CatalogVersion {
		t.Fatal("fresh quote not at the active versions")
	}
	if e.count(`SELECT count(*) FROM orders`) != 0 {
		t.Fatal("expired quote produced an order")
	}
	// The original quote still replays.
	if rp, err := e.quotes.Replay(ctx, q.QuoteID); err != nil || !rp.Match {
		t.Fatalf("replay: %v", err)
	}
}

// Revocation committed before checkout: the rule is gone at checkout.
// Checkout holding the revocation lock: the revocation waits for it.
func TestRevocationOrderings(t *testing.T) {
	e := newEnv(t)
	q := e.quote(e.instance, "c1", time.Time{}, "fries")
	if !strings.Contains(string(q.Applied), "REV") {
		t.Fatalf("fixture: %s", q.Applied)
	}
	if err := e.db.Revoke(ctx, "REV", "ops", "test"); err != nil {
		t.Fatal(err)
	}
	r := e.redeem(e.instance, app, "r1", q)
	if r.Response.Code != "price_changed" || r.Response.Reason != "revoked" {
		t.Fatalf("%+v", r.Response)
	}
	if rp, err := e.quotes.Replay(ctx, q.QuoteID); err != nil || !rp.Match {
		t.Fatalf("replay after revocation: %v", err)
	}

	// Checkout first: an in-flight checkout holds the lock shared; the
	// revocation cannot commit until it ends.
	hold, _, err := e.db.BeginOperation(ctx, postgres.Op{PrincipalID: "test", Scope: "hold", Key: "hold", Fingerprint: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := hold.LockRevocationsShared(ctx); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan time.Duration)
	go func() {
		w, err := e.db.RevokeLocked(ctx, "FAM-A", "ops", "test")
		if err != nil {
			t.Error(err)
		}
		revoked <- w
	}()
	select {
	case <-revoked:
		t.Fatal("revocation committed while a checkout held the lock")
	case <-time.After(300 * time.Millisecond):
	}
	hold.Rollback(ctx)
	if w := <-revoked; w < 200*time.Millisecond {
		t.Fatalf("revocation waited only %v", w)
	}
}
