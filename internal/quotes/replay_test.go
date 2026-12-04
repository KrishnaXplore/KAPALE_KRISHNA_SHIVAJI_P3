package quotes_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
)

// boundaryAt is 23:59:59.999999 local in London (BST, UTC+1) on a
// Wednesday: inside LATE's 22:00–24:00 window.
var boundaryAt = time.Date(2027, 7, 14, 22, 59, 59, 999999000, time.UTC)

type stored struct {
	id       string
	boundary bool
}

// 200/200: quotes over three rule versions and two catalog versions,
// including expired, missing-facts, revoked-at-creation and
// subsequently-revoked cases and a business-time boundary, all replay to
// the stored total and trace hash from a cold store and a warm one.
func TestReplay200(t *testing.T) {
	e := newEnv(t)
	var qs []stored
	seed := uint64(1000)
	expiredAt := time.Now().Add(-48 * time.Hour).UTC()
	var budgetSkips int
	create := func(n int, boundaryEvery int) {
		for made := 0; made < n; seed++ {
			i := len(qs)
			customer := []string{"cust-1", "nofacts-" + fmt.Sprint(i), "", "cust-0"}[i%4]
			at, boundary := generator.PricingAt, false
			switch {
			case boundaryEvery > 0 && made%boundaryEvery == 0:
				at, boundary = boundaryAt, true
			case i%5 == 0:
				at = expiredAt
			}
			q, err := e.svc.Create(ctx, stamp(e.store.Active(), "svc", fmt.Sprintf("rq-%d", seed), at), cart(seed, customer))
			if errors.Is(err, pricing.ErrSearchBudget) {
				budgetSkips++
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			qs = append(qs, stored{q.Row.QuoteID, boundary})
			made++
		}
	}
	e.publish(t, rulesDoc(450), london) // R1, C1
	create(50, 0)
	e.publish(t, rulesDoc(470, lateRule), nil) // R2
	create(50, 5)
	if err := e.db.Revoke(ctx, "P0003", "ops", "test", time.Now()); err != nil { // revoked at creation from here on
		t.Fatal(err)
	}
	e.publish(t, nil, generator.CatalogJSON("America/New_York")) // C2
	create(50, 0)
	e.publish(t, rulesDoc(500, lateRule), london) // R3, C3 (London again: new version)
	create(50, 5)
	// Subsequently revoked: later revocations never change stored quotes.
	for _, id := range []string{"P0040", "P0041", "P0010", "LATE"} {
		if err := e.db.Revoke(ctx, id, "ops", "test", time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	var stats struct{ ruleVs, catVs, expired, noFacts, revoked int }
	e.db.Pool.QueryRow(ctx, `SELECT count(DISTINCT rule_version), count(DISTINCT catalog_version),
		count(*) FILTER (WHERE redeem_by < now()), count(*) FILTER (WHERE customer_id IS NOT NULL AND NOT facts_available),
		count(*) FILTER (WHERE cardinality(revoked) > 0) FROM quotes`).
		Scan(&stats.ruleVs, &stats.catVs, &stats.expired, &stats.noFacts, &stats.revoked)
	if len(qs) != 200 || stats.ruleVs < 3 || stats.catVs < 2 || stats.expired == 0 || stats.noFacts == 0 || stats.revoked == 0 {
		t.Fatalf("coverage: %d quotes, %+v", len(qs), stats)
	}

	replayAll := func(label string, svc *quotes.Service) {
		var times []time.Duration
		for _, q := range qs {
			start := time.Now()
			r, err := svc.Replay(ctx, q.id)
			times = append(times, time.Since(start))
			if err != nil {
				t.Fatalf("%s %s: %v", label, q.id, err)
			}
			if !r.Match {
				t.Fatalf("%s %s: no match", label, q.id)
			}
		}
		slices.Sort(times)
		t.Logf("%s replay: 200/200 match; p50 %v p95 %v max %v", label, times[len(times)/2], times[len(times)*95/100], times[len(times)-1])
	}
	cold := quotes.NewStore(e.db, 0) // no active pair: every version is historical
	svc := *e.svc
	svc.Store = cold
	replayAll("cold", &svc)
	replayAll("warm", &svc)
	s := cold.Stats()
	t.Logf("cache: loads %d, hits %d (hit rate %.1f%%), coalesced %d, peak rules %d; skipped %d carts over budget; %+v",
		s.Loads, s.CacheHits, 100*float64(s.CacheHits)/float64(s.CacheHits+s.Loads), s.Coalesced, s.PeakRules, budgetSkips, stats)

	// Business-time boundary: re-deriving business time with substitute
	// offset rules for the zone (UTC+2: 00:59 Thursday) would change the
	// result; replay uses the saved weekday and minute and still matches.
	substitute := time.FixedZone("Europe/London", 2*3600)
	changed := 0
	for _, q := range qs {
		if !q.boundary {
			continue
		}
		row, err := e.db.Quote(ctx, q.id)
		if err != nil {
			t.Fatal(err)
		}
		if row.BusinessMinute != 1439 || row.BusinessWeekday != int(time.Wednesday) {
			t.Fatalf("%s saved %d/%d", q.id, row.BusinessWeekday, row.BusinessMinute)
		}
		snap, err := cold.Rules(ctx, row.RuleVersion)
		if err != nil {
			t.Fatal(err)
		}
		skus, err := quotes.DecodeLines(row.Lines)
		if err != nil {
			t.Fatal(err)
		}
		var facts *rules.CustomerFacts
		if row.FactsAvailable {
			f, _, _ := e.facts.Facts(ctx, row.CustomerID)
			facts = f.Facts
		}
		revoked := map[string]bool{}
		for _, id := range row.Revoked {
			revoked[id] = true
		}
		res, err := pricing.Price(pricing.Request{Rules: snap, Input: rules.EvalInput{At: row.EvaluatedAt, Location: substitute,
			Branch: row.Branch, Channel: row.Channel, Lines: skus, Facts: facts, Revoked: revoked}},
			pricing.Options{SearchVersion: row.SearchVersion, WorkBudget: row.WorkBudget})
		if err != nil {
			t.Fatal(err)
		}
		if res.Total != row.Total {
			changed++
		}
		if r, err := svc.Replay(ctx, q.id); err != nil || !r.Match {
			t.Fatalf("boundary %s: %v", q.id, err)
		}
	}
	if changed == 0 {
		t.Fatal("boundary case is vacuous: substitute offsets change no total")
	}
	t.Logf("business-time boundary: %d quotes would reprice differently under substitute offsets; all replay to their stored hash", changed)

	// Unsupported recorded versions.
	row, _ := e.db.Quote(ctx, qs[0].id)
	cp := *row
	cp.QuoteID, cp.RequestID, cp.SemanticsVersion = "q_01ARZ3NDEKTSV4RRFFQ69G5FAV", "unsupported", 2
	if _, _, _, err := e.db.InsertQuote(ctx, &cp); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Replay(ctx, cp.QuoteID); !errors.Is(err, quotes.ErrUnsupported) {
		t.Fatalf("unsupported: %v", err)
	}
}
