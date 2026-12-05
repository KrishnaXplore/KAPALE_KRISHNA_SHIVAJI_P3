package control_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"p3/internal/control"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/internal/quotes"
	"p3/internal/rules"
)

var ctx = context.Background()

// ruleDoc is a rule set with one 10%-off rule per id; "id=key" sets a
// limit_key.
func ruleDoc(ids ...string) []byte {
	var rs []string
	for _, spec := range ids {
		id, key, _ := strings.Cut(spec, "=")
		lk := ""
		if key != "" {
			lk = fmt.Sprintf(`"limit_key":%q,`, key)
		}
		rs = append(rs, fmt.Sprintf(`{"id":%q,%s"name":"r","availability":{"branches":["B1"]},`+
			`"pattern":[{"slot":"item","select":{"category":{"in":["food"]}},"qty":1,"role":"target","pick":"any"}],`+
			`"benefit":{"type":"percent_off","slot":"item","basis_points":1000},"policy":{"priority":1}}`, id, lk))
	}
	return []byte(`{"schema_version":1,"rules":[` + strings.Join(rs, ",") + `]}`)
}

func catDoc(price int) []byte {
	return []byte(fmt.Sprintf(`{"schema_version":1,"timezone":"Europe/London","items":[{"sku":"a","category":"food","brand":"x","prices":[{"branch":"B1","unit_price":%d}]}]}`, price))
}

func active(t *testing.T, db *postgres.DB) postgres.Active {
	t.Helper()
	a, err := db.ActivePointer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func count(t *testing.T, db *postgres.DB, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFirstPublishNeedsBothSides(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	o, err := p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A")})
	if !errors.Is(err, postgres.ErrIncompletePair) || o.State != "failed" {
		t.Fatalf("%+v %v", o, err)
	}
	if _, err := db.ActivePointer(ctx); !errors.Is(err, postgres.ErrNoActive) {
		t.Fatalf("pointer exists: %v", err)
	}
	if n := count(t, db, `SELECT count(*) FROM promotion_ids`); n != 0 {
		t.Fatalf("%d IDs registered by a failed publish", n)
	}
	o, err = p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)})
	if err != nil || o.State != "active" || o.Active.Epoch != 1 {
		t.Fatalf("%+v %v", o, err)
	}
	if got := active(t, db); got != o.Active {
		t.Fatalf("pointer %+v, outcome %+v", got, o.Active)
	}
	if n := count(t, db, `SELECT count(*) FROM audit_log WHERE action = 'publish'`); n != 1 {
		t.Fatalf("%d audit entries", n)
	}
}

func TestRetryAndIdempotency(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	req := control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)}
	first, err := p.Publish(ctx, req)
	if err != nil || first.Retry {
		t.Fatalf("%+v %v", first, err)
	}
	// Same payload, different formatting: the recorded outcome, nothing new.
	again := req
	again.Rules = []byte(" \n" + string(req.Rules))
	o, err := p.Publish(ctx, again)
	if err != nil || !o.Retry || o.Active != first.Active {
		t.Fatalf("retry %+v %v", o, err)
	}
	if n := count(t, db, `SELECT count(*) FROM rule_versions`); n != 1 {
		t.Fatalf("retry stored a version (%d)", n)
	}
	// Different payload under the same ID.
	diff := req
	diff.Catalog = catDoc(600)
	if _, err := p.Publish(ctx, diff); !errors.Is(err, control.ErrIdempotency) {
		t.Fatalf("reused ID: %v", err)
	}
	if active(t, db) != first.Active {
		t.Fatal("pointer moved")
	}
}

// A prepared request whose activation never ran (lost response, crash) is
// resumed by a retry with the same publish_id.
func TestResumePrepared(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	if _, err := p.Publish(ctx, control.Request{PublishID: "p0", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	crash := errors.New("crash before activation")
	p.Hook = func(context.Context, control.Versions) error { panic(crash) }
	func() {
		defer func() { recover() }()
		p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Catalog: catDoc(700)})
	}()
	rec, err := db.Publish(ctx, "p1")
	if err != nil || rec.State != "prepared" {
		t.Fatalf("%+v %v", rec, err)
	}
	p.Hook = nil
	o, err := p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Catalog: catDoc(700)})
	if err != nil || o.State != "active" || !o.Retry || o.Active.Epoch != 2 {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestOneSidePublish(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	o1, err := p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)})
	if err != nil {
		t.Fatal(err)
	}
	o2, err := p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Catalog: catDoc(550)})
	if err != nil || o2.Active.RuleVersion != o1.Active.RuleVersion || o2.Active.CatalogVersion == o1.Active.CatalogVersion || o2.Active.Epoch != 2 {
		t.Fatalf("catalog only: %+v → %+v %v", o1.Active, o2.Active, err)
	}
	o3, err := p.Publish(ctx, control.Request{PublishID: "p3", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
	if err != nil || o3.Active.CatalogVersion != o2.Active.CatalogVersion || o3.Active.RuleVersion == o2.Active.RuleVersion || o3.Active.Epoch != 3 {
		t.Fatalf("rules only: %+v → %+v %v", o2.Active, o3.Active, err)
	}
}

func historyPaths(err error) []string {
	var he *postgres.HistoryError
	if !errors.As(err, &he) {
		return nil
	}
	var out []string
	for _, v := range he.Violations {
		field := "id"
		if v.Kind == "limit_key_changed" {
			field = "limit_key"
		}
		out = append(out, fmt.Sprintf("/rules/%d/%s", v.Index, field))
	}
	return out
}

func TestHistory(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	if _, err := p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A", "B=kb"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	// limit_key of B changes: rejected at the rule's document path (the
	// compiler-limit-key-changed fixture case: /rules/0/limit_key).
	_, err := p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("B=other", "A")})
	if got := historyPaths(err); len(got) != 1 || got[0] != "/rules/0/limit_key" {
		t.Fatalf("limit_key change: %v (%v)", got, err)
	}
	// Dropping B retires it…
	if _, err := p.Publish(ctx, control.Request{PublishID: "p3", RequestedBy: "ops", Rules: ruleDoc("A")}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM promotion_ids WHERE rule_id = 'B' AND retired_at IS NOT NULL`); n != 1 {
		t.Fatal("B not retired")
	}
	// …for good, even with its original limit_key.
	before := active(t, db)
	_, err = p.Publish(ctx, control.Request{PublishID: "p4", RequestedBy: "ops", Rules: ruleDoc("C", "B=kb")})
	if got := historyPaths(err); len(got) != 1 || got[0] != "/rules/1/id" {
		t.Fatalf("retired reuse: %v (%v)", got, err)
	}
	if active(t, db) != before {
		t.Fatal("pointer moved")
	}
	if n := count(t, db, `SELECT count(*) FROM promotion_ids WHERE rule_id = 'C'`); n != 0 {
		t.Fatal("C registered by a rejected publish")
	}
}

// A publish that activates while another sits between prepare and
// activation makes the latter stale (409 version_conflict).
func TestConflictingPrepareIsStale(t *testing.T) {
	db := pgtest.Open(t)
	base := &control.Publisher{DB: db}
	if _, err := base.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A", "B"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	// While p2 (keeps B) sits between prepare and activation, p3 retires B.
	p := &control.Publisher{DB: db, Hook: func(context.Context, control.Versions) error {
		_, err := base.Publish(ctx, control.Request{PublishID: "p3", RequestedBy: "ops", Rules: ruleDoc("A")})
		return err
	}}
	_, err := p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
	if !errors.Is(err, control.ErrStale) {
		t.Fatalf("%v", err)
	}
	rec, _ := db.Publish(ctx, "p2")
	if rec.State != "failed" || active(t, db).Epoch != 2 {
		t.Fatalf("%+v epoch %d", rec, active(t, db).Epoch)
	}
}

// History is rechecked under the activation lock, not only at prepare: a
// registry change between the two (here made directly, epoch unchanged)
// still rejects the activation.
func TestHistoryRecheckedAtActivation(t *testing.T) {
	db := pgtest.Open(t)
	base := &control.Publisher{DB: db}
	if _, err := base.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A", "B"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	p := &control.Publisher{DB: db, Hook: func(context.Context, control.Versions) error {
		_, err := db.Pool.Exec(ctx, `UPDATE promotion_ids SET retired_at = now(), retired_version = first_version WHERE rule_id = 'B'`)
		return err
	}}
	_, err := p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
	if got := historyPaths(err); len(got) != 1 || got[0] != "/rules/1/id" {
		t.Fatalf("%v (%v)", got, err)
	}
	if rec, _ := db.Publish(ctx, "p2"); rec.State != "failed" || active(t, db).Epoch != 1 {
		t.Fatalf("%+v", rec)
	}
}

func TestHookFailureLeavesActiveUnchanged(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	o1, err := p.Publish(ctx, control.Request{PublishID: "p1", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)})
	if err != nil {
		t.Fatal(err)
	}
	p.Hook = func(context.Context, control.Versions) error { return errors.New("replica r2 cannot load") }
	o, err := p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
	if err == nil || o.State != "failed" || !strings.Contains(o.Error, "r2") {
		t.Fatalf("%+v %v", o, err)
	}
	if active(t, db) != o1.Active {
		t.Fatal("pointer moved")
	}
	if n := count(t, db, `SELECT count(*) FROM promotion_ids WHERE rule_id = 'B'`); n != 0 {
		t.Fatal("B registered")
	}
	// The failed outcome is recorded: a retry returns it, not a new attempt.
	p.Hook = nil
	o, err = p.Publish(ctx, control.Request{PublishID: "p2", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
	if err != nil || o.State != "failed" || !o.Retry {
		t.Fatalf("%+v %v", o, err)
	}
}

// Concurrent publishes prepared at the same epoch: per epoch exactly one
// activates, the rest are stale; epochs have no gaps or repeats.
func TestConcurrentPublishes(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	if _, err := p.Publish(ctx, control.Request{PublishID: "seed", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	const n = 12
	var wg sync.WaitGroup
	outs := make([]control.Outcome, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], errs[i] = p.Publish(ctx, control.Request{PublishID: fmt.Sprintf("c%d", i), RequestedBy: "ops", Catalog: catDoc(600 + i)})
		}(i)
	}
	wg.Wait()
	epochs := map[int64]bool{}
	ok := 0
	for i := range outs {
		switch {
		case errs[i] == nil:
			ok++
			if epochs[outs[i].Active.Epoch] {
				t.Fatalf("epoch %d twice", outs[i].Active.Epoch)
			}
			epochs[outs[i].Active.Epoch] = true
		case errors.Is(errs[i], control.ErrStale):
		default:
			t.Fatalf("c%d: %v", i, errs[i])
		}
	}
	if ok == 0 || active(t, db).Epoch != int64(1+ok) {
		t.Fatalf("%d activated, epoch %d", ok, active(t, db).Epoch)
	}
	if got := count(t, db, `SELECT count(*) FROM publish_requests WHERE state = 'active'`); got != ok+1 {
		t.Fatalf("%d active records, %d activations", got, ok+1)
	}
	if got := count(t, db, `SELECT count(*) FROM publish_requests WHERE state = 'prepared'`); got != 0 {
		t.Fatalf("%d left prepared", got)
	}
}

// The same publish_id sent concurrently activates once; every caller gets
// the same outcome.
func TestConcurrentSameID(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	if _, err := p.Publish(ctx, control.Request{PublishID: "seed", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(500)}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	outs := make([]control.Outcome, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], errs[i] = p.Publish(ctx, control.Request{PublishID: "same", RequestedBy: "ops", Rules: ruleDoc("A", "B")})
		}(i)
	}
	wg.Wait()
	for i := range outs {
		if errs[i] != nil || outs[i].State != "active" || outs[i].Active != outs[0].Active {
			t.Fatalf("caller %d: %+v %v (first %+v)", i, outs[i], errs[i], outs[0])
		}
	}
	if e := active(t, db).Epoch; e != 2 {
		t.Fatalf("epoch %d", e)
	}
	if got := count(t, db, `SELECT count(*) FROM rule_versions`); got != 2 {
		t.Fatalf("%d rule versions (losers must store nothing)", got)
	}
}

func TestValidationErrors(t *testing.T) {
	db := pgtest.Open(t)
	p := &control.Publisher{DB: db}
	if _, err := p.Publish(ctx, control.Request{PublishID: "p", RequestedBy: "ops"}); !errors.Is(err, control.ErrEmpty) {
		t.Fatal(err)
	}
	if _, err := p.Publish(ctx, control.Request{PublishID: "p", RequestedBy: "ops", Rules: []byte(`{"schema_version":1,"rules":[{}]}`), Catalog: catDoc(1)}); err == nil {
		t.Fatal("invalid rules accepted")
	}
	if _, err := p.Publish(ctx, control.Request{PublishID: "p", RequestedBy: "ops", Rules: ruleDoc("A"), Catalog: catDoc(-1)}); err == nil {
		t.Fatal("invalid catalog accepted")
	}
	if n := count(t, db, `SELECT count(*) FROM publish_requests`); n != 0 {
		t.Fatalf("%d requests stored for invalid input", n)
	}
}

// The producer can be cancelled while waiting for cart admission. A partial
// simulation must release its worker slot and cannot satisfy the publish gate.
func TestSimulationAdmissionCancellation(t *testing.T) {
	db := pgtest.Open(t)
	cart := quotes.SimCart{Branch: "B1", At: time.Now(), Location: time.UTC,
		Lines: []rules.Line{{Qty: 1, Item: rules.Item{SKU: "a", Category: "food", UnitPrice: 500}}}}
	svc := &control.Service{DB: db, SimWorkers: 2, SimCartsPerSecond: 20}
	for range 8 {
		svc.Corpus = append(svc.Corpus, cart)
	}
	draft, err := svc.SaveDraft(ctx, "", "rules", ruleDoc("A"), "editor")
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = svc.Simulate(short, draft, time.Now().Add(-time.Hour), 100, "editor")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted simulation returned %v", err)
	}
	if n := count(t, db, "SELECT count(*) FROM simulations"); n != 0 {
		t.Fatalf("partial simulation stored %d results", n)
	}
	res, err := svc.Simulate(ctx, draft, time.Now().Add(-time.Hour), 100, "editor")
	if err != nil {
		t.Fatal(err)
	}
	if res.Carts != 8 || res.Orders != 0 || res.RuleUsage["A"] != 8 || !res.Publishable {
		t.Fatalf("completed simulation %+v", res)
	}
}
