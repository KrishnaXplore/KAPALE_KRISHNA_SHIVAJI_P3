// Package invariants checks all seven database-wide correctness invariants
// (docs/phases/phase-8.md §2) inside a single read-only REPEATABLE READ
// transaction, returning any offending rows as Violations.
package invariants

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"p3/internal/checkout"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// Options configures an invariant check run.
type Options struct {
	// ReplayLimit is the maximum number of quotes to replay (0 uses the default
	// 200; a negative value replays every quote).
	ReplayLimit int
}

// Violation is one invariant failure with its offending row or entity.
type Violation struct {
	Check  string
	Detail string
}

func (v Violation) String() string {
	return fmt.Sprintf("[%s] %s", v.Check, v.Detail)
}

// Report summarizes an invariant check run.
type Report struct {
	Violations      []Violation
	QuotesChecked   int
	ReplaysChecked  int
	OrdersChecked   int
	ClaimsChecked   int
	RefundsChecked  int
	VisitsChecked   int
	OpsChecked      int
	VersionsChecked int
}

func (r *Report) add(check, detail string) {
	r.Violations = append(r.Violations, Violation{Check: check, Detail: detail})
}

// ParseReplayFlag parses "all" (-1) or a positive integer for -replay.
func ParseReplayFlag(s string) (int, error) {
	if strings.EqualFold(strings.TrimSpace(s), "all") {
		return -1, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid -replay %q: want positive integer or \"all\"", s)
	}
	return n, nil
}

// Check runs all 7 invariant checks in a single read-only REPEATABLE READ
// transaction.
func Check(ctx context.Context, db *postgres.DB, opts Options) (*Report, error) {
	if opts.ReplayLimit == 0 {
		opts.ReplayLimit = 200
	}
	tx, err := db.Pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("invariants: begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	rep := &Report{}
	if err := checkQuotes(ctx, tx, opts.ReplayLimit, rep); err != nil {
		return nil, err
	}
	if err := checkOrders(ctx, tx, rep); err != nil {
		return nil, err
	}
	if err := checkClaims(ctx, tx, rep); err != nil {
		return nil, err
	}
	if err := checkRefunds(ctx, tx, rep); err != nil {
		return nil, err
	}
	if err := checkVisits(ctx, tx, rep); err != nil {
		return nil, err
	}
	if err := checkOperations(ctx, tx, rep); err != nil {
		return nil, err
	}
	if err := checkVersionsAndAudit(ctx, tx, rep); err != nil {
		return nil, err
	}
	return rep, nil
}

type savedUnit struct {
	Line      int      `json:"line"`
	Unit      int      `json:"unit"`
	Price     int64    `json:"price"`
	Paid      int64    `json:"paid"`
	Discounts [][2]any `json:"discounts"`
}

type savedLine struct {
	SKU       string      `json:"sku"`
	Qty       int         `json:"qty"`
	Category  string      `json:"category"`
	Brand     string      `json:"brand"`
	Tags      []string    `json:"tags"`
	Attrs     [][2]string `json:"attrs"`
	UnitPrice int64       `json:"unit_price"`
}

type savedFacts struct {
	VisitsThisMonth int64               `json:"visits_this_month"`
	Segments        []string            `json:"segments"`
	Redemptions     map[string][]string `json:"redemptions"`
}

func checkQuotes(ctx context.Context, tx pgx.Tx, replayLimit int, rep *Report) error {
	rows, err := tx.Query(ctx, `
		SELECT quote_id, rule_version, catalog_version, semantics_version, search_version, work_budget,
		       branch, channel, evaluated_at, business_weekday, business_minute,
		       lines, facts_available, facts, revoked,
		       gross, item_discount, order_discount, total, allocations, trace, trace_hash
		FROM quotes
		ORDER BY quote_id DESC`)
	if err != nil {
		return fmt.Errorf("invariants: query quotes: %w", err)
	}
	defer rows.Close()

	type replayJob struct {
		quoteID          string
		ruleVersion      int64
		catalogVersion   int64
		semanticsVersion int
		searchVersion    int
		workBudget       int
		branch           string
		channel          string
		evaluatedAt      time.Time
		weekday          int
		minute           int
		linesJSON        []byte
		factsAvail       bool
		factsJSON        []byte
		revoked          []string
		total            int64
		traceHash        string
	}
	var jobs []replayJob

	for rows.Next() {
		var j replayJob
		var allocJSON, traceBytes []byte
		var gross, itemDisc, orderDisc int64
		if err := rows.Scan(
			&j.quoteID, &j.ruleVersion, &j.catalogVersion, &j.semanticsVersion, &j.searchVersion, &j.workBudget,
			&j.branch, &j.channel, &j.evaluatedAt, &j.weekday, &j.minute,
			&j.linesJSON, &j.factsAvail, &j.factsJSON, &j.revoked,
			&gross, &itemDisc, &orderDisc, &j.total, &allocJSON, &traceBytes, &j.traceHash,
		); err != nil {
			return fmt.Errorf("invariants: scan quote: %w", err)
		}
		rep.QuotesChecked++
		if err := validateQuoteRow(j.quoteID, gross, itemDisc, orderDisc, j.total, allocJSON, traceBytes, j.traceHash); err != nil {
			rep.add("quotes", err.Error())
		}
		if replayLimit < 0 || len(jobs) < replayLimit {
			jobs = append(jobs, j)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("invariants: quotes rows: %w", err)
	}

	snapCache := map[int64]*rules.Snapshot{}
	for _, j := range jobs {
		rep.ReplaysChecked++
		snap, ok := snapCache[j.ruleVersion]
		if !ok {
			var canonical []byte
			if err := tx.QueryRow(ctx, `SELECT canonical FROM rule_versions WHERE version_id = $1`, j.ruleVersion).Scan(&canonical); err != nil {
				rep.add("quotes", fmt.Sprintf("quote %s: load rule_version %d: %v", j.quoteID, j.ruleVersion, err))
				continue
			}
			compiled, err := rules.Compile(canonical)
			if err != nil {
				rep.add("quotes", fmt.Sprintf("quote %s: compile rule_version %d: %v", j.quoteID, j.ruleVersion, err))
				continue
			}
			snap = compiled
			snapCache[j.ruleVersion] = snap
		}
		lines, err := decodeSavedLines(j.linesJSON)
		if err != nil {
			rep.add("quotes", fmt.Sprintf("quote %s: decode lines: %v", j.quoteID, err))
			continue
		}
		var facts *rules.CustomerFacts
		if j.factsAvail && len(j.factsJSON) > 0 {
			facts, err = decodeSavedFacts(j.factsJSON)
			if err != nil {
				rep.add("quotes", fmt.Sprintf("quote %s: decode facts: %v", j.quoteID, err))
				continue
			}
		}
		revoked := map[string]bool{}
		for _, id := range j.revoked {
			revoked[id] = true
		}
		res, err := pricing.Price(pricing.Request{
			Rules: snap,
			Input: rules.EvalInput{
				At:      j.evaluatedAt,
				Branch:  j.branch,
				Channel: j.channel,
				Lines:   lines,
				Facts:   facts,
				Revoked: revoked,
				Business: &rules.BusinessTime{
					Weekday: time.Weekday(j.weekday),
					Minute:  j.minute,
				},
			},
		}, pricing.Options{SearchVersion: j.searchVersion, WorkBudget: j.workBudget})
		if err != nil {
			rep.add("quotes", fmt.Sprintf("quote %s: replay price: %v", j.quoteID, err))
			continue
		}
		hash, err := res.TraceHash(pricing.TraceMeta{
			RuleVersion:      j.ruleVersion,
			CatalogVersion:   j.catalogVersion,
			SemanticsVersion: int64(j.semanticsVersion),
		})
		if err != nil {
			rep.add("quotes", fmt.Sprintf("quote %s: replay trace_hash: %v", j.quoteID, err))
			continue
		}
		if res.Total != j.total || hash != j.traceHash {
			rep.add("quotes", fmt.Sprintf("quote %s: replay mismatch: got total=%d hash=%s, want total=%d hash=%s",
				j.quoteID, res.Total, hash, j.total, j.traceHash))
		}
	}
	return nil
}

func validateQuoteRow(quoteID string, gross, itemDisc, orderDisc, total int64, allocJSON, traceBytes []byte, traceHash string) error {
	if gross-itemDisc-orderDisc != total {
		return fmt.Errorf("quote %s: %d - %d - %d != %d", quoteID, gross, itemDisc, orderDisc, total)
	}
	var units []savedUnit
	if err := json.Unmarshal(allocJSON, &units); err != nil {
		return fmt.Errorf("quote %s: decode allocations: %w", quoteID, err)
	}
	var sumPaid int64
	for _, u := range units {
		sumPaid += u.Paid
		var sumDisc int64
		for _, d := range u.Discounts {
			amt, ok := d[1].(float64)
			if !ok {
				return fmt.Errorf("quote %s: unit (%d,%d) non-numeric discount %v", quoteID, u.Line, u.Unit, d[1])
			}
			sumDisc += int64(amt)
		}
		if sumDisc != u.Price-u.Paid {
			return fmt.Errorf("quote %s: unit (%d,%d) discounts=%d != price(%d)-paid(%d)",
				quoteID, u.Line, u.Unit, sumDisc, u.Price, u.Paid)
		}
	}
	if sumPaid != total {
		return fmt.Errorf("quote %s: allocations paid sum=%d != total=%d", quoteID, sumPaid, total)
	}
	sum := sha256.Sum256(traceBytes)
	wantHash := "sha256:" + hex.EncodeToString(sum[:])
	if wantHash != traceHash {
		return fmt.Errorf("quote %s: trace_hash=%s, recomputed=%s", quoteID, traceHash, wantHash)
	}
	return nil
}

func decodeSavedLines(raw []byte) ([]rules.Line, error) {
	var sl []savedLine
	if err := json.Unmarshal(raw, &sl); err != nil {
		return nil, err
	}
	out := make([]rules.Line, len(sl))
	for i, l := range sl {
		attrs := make([]rules.Attr, len(l.Attrs))
		for j, a := range l.Attrs {
			attrs[j] = rules.Attr{Name: a[0], Value: a[1]}
		}
		out[i] = rules.Line{
			Item: rules.Item{
				SKU:       l.SKU,
				Category:  l.Category,
				Brand:     l.Brand,
				Tags:      l.Tags,
				Attrs:     attrs,
				UnitPrice: l.UnitPrice,
			},
			Qty: l.Qty,
		}
	}
	return out, nil
}

func decodeSavedFacts(raw []byte) (*rules.CustomerFacts, error) {
	var sf savedFacts
	if err := json.Unmarshal(raw, &sf); err != nil {
		return nil, err
	}
	f := &rules.CustomerFacts{
		VisitsThisMonth: sf.VisitsThisMonth,
		Segments:        sf.Segments,
		Redemptions:     make(map[string][]time.Time, len(sf.Redemptions)),
	}
	for k, ts := range sf.Redemptions {
		for _, s := range ts {
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, err
			}
			f.Redemptions[k] = append(f.Redemptions[k], t)
		}
	}
	return f, nil
}

func checkOrders(ctx context.Context, tx pgx.Tx, rep *Report) error {
	// Duplicate quote_id check.
	dupRows, err := tx.Query(ctx, `SELECT quote_id FROM orders GROUP BY quote_id HAVING COUNT(*) > 1`)
	if err != nil {
		return fmt.Errorf("invariants: order duplicates: %w", err)
	}
	for dupRows.Next() {
		var qid string
		if err := dupRows.Scan(&qid); err != nil {
			dupRows.Close()
			return err
		}
		rep.add("orders", fmt.Sprintf("quote %s has multiple orders", qid))
	}
	dupRows.Close()

	rows, err := tx.Query(ctx, `
		SELECT o.order_id, o.quote_id, o.total, q.status, q.allocations
		FROM orders o
		JOIN quotes q ON q.quote_id = o.quote_id`)
	if err != nil {
		return fmt.Errorf("invariants: query orders: %w", err)
	}
	defer rows.Close()

	type orderInfo struct {
		orderID string
		quoteID string
		total   int64
		status  string
		alloc   []savedUnit
	}
	var orders []orderInfo
	for rows.Next() {
		var oi orderInfo
		var allocJSON []byte
		if err := rows.Scan(&oi.orderID, &oi.quoteID, &oi.total, &oi.status, &allocJSON); err != nil {
			return fmt.Errorf("invariants: scan order: %w", err)
		}
		if err := json.Unmarshal(allocJSON, &oi.alloc); err != nil {
			rep.add("orders", fmt.Sprintf("order %s: decode quote %s allocations: %v", oi.orderID, oi.quoteID, err))
			continue
		}
		orders = append(orders, oi)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, oi := range orders {
		rep.OrdersChecked++
		if oi.status != "redeemed" {
			rep.add("orders", fmt.Sprintf("order %s: quote %s status=%q, want redeemed", oi.orderID, oi.quoteID, oi.status))
		}
		uRows, err := tx.Query(ctx, `SELECT line, unit, paid FROM order_units WHERE order_id = $1 ORDER BY line, unit`, oi.orderID)
		if err != nil {
			return fmt.Errorf("invariants: query order_units: %w", err)
		}
		type unitKey struct{ line, unit int }
		got := map[unitKey]int64{}
		var sumPaid int64
		for uRows.Next() {
			var k unitKey
			var paid int64
			if err := uRows.Scan(&k.line, &k.unit, &paid); err != nil {
				uRows.Close()
				return err
			}
			got[k] = paid
			sumPaid += paid
		}
		uRows.Close()
		if sumPaid != oi.total {
			rep.add("orders", fmt.Sprintf("order %s: order_units sum=%d != order.total=%d", oi.orderID, sumPaid, oi.total))
		}
		if len(got) != len(oi.alloc) {
			rep.add("orders", fmt.Sprintf("order %s: %d order_units != %d quote allocations", oi.orderID, len(got), len(oi.alloc)))
			continue
		}
		for _, a := range oi.alloc {
			p, ok := got[unitKey{a.Line, a.Unit}]
			if !ok || p != a.Paid {
				rep.add("orders", fmt.Sprintf("order %s: unit (%d,%d) paid=%d (present=%v) != quote allocation %d",
					oi.orderID, a.Line, a.Unit, p, ok, a.Paid))
			}
		}
	}
	return nil
}

func checkClaims(ctx context.Context, tx pgx.Tx, rep *Report) error {
	// 1. One claim per limit_key per order.
	dupRows, err := tx.Query(ctx, `SELECT order_id, limit_key FROM redemption_events GROUP BY order_id, limit_key HAVING COUNT(*) > 1`)
	if err != nil {
		return fmt.Errorf("invariants: claim duplicates: %w", err)
	}
	for dupRows.Next() {
		var oid, lk string
		if err := dupRows.Scan(&oid, &lk); err != nil {
			dupRows.Close()
			return err
		}
		rep.add("claims", fmt.Sprintf("order %s has multiple claims for limit_key %s", oid, lk))
	}
	dupRows.Close()

	// 2. Rolling window check per (customer_id, limit_key).
	rows, err := tx.Query(ctx, `
		SELECT e.customer_id, e.limit_key, e.rule_id, e.redeemed_at, q.rule_version
		FROM redemption_events e
		JOIN orders o ON o.order_id = e.order_id
		JOIN quotes q ON q.quote_id = o.quote_id
		ORDER BY e.customer_id, e.limit_key, e.redeemed_at`)
	if err != nil {
		return fmt.Errorf("invariants: query claims: %w", err)
	}
	defer rows.Close()

	type claim struct {
		at          time.Time
		ruleID      string
		ruleVersion int64
	}
	type ck struct {
		customerID string
		limitKey   string
	}
	grouped := map[ck][]claim{}
	versionsNeeded := map[int64]bool{}
	for rows.Next() {
		var cust, lk, rid string
		var at time.Time
		var rv int64
		if err := rows.Scan(&cust, &lk, &rid, &at, &rv); err != nil {
			return fmt.Errorf("invariants: scan claim: %w", err)
		}
		rep.ClaimsChecked++
		k := ck{cust, lk}
		grouped[k] = append(grouped[k], claim{at: at, ruleID: rid, ruleVersion: rv})
		versionsNeeded[rv] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}

	limitsByVersion := map[int64]map[string]rules.CustomerLimit{}
	for rv := range versionsNeeded {
		var canonical []byte
		if err := tx.QueryRow(ctx, `SELECT canonical FROM rule_versions WHERE version_id = $1`, rv).Scan(&canonical); err != nil {
			return fmt.Errorf("invariants: load rule_version %d for claims: %w", rv, err)
		}
		snap, err := rules.Compile(canonical)
		if err != nil {
			return fmt.Errorf("invariants: compile rule_version %d for claims: %w", rv, err)
		}
		m := map[string]rules.CustomerLimit{}
		for i := 0; i < snap.Len(); i++ {
			r := snap.Rule(i)
			if r.Policy.Limit != nil {
				m[r.ID] = *r.Policy.Limit
			}
		}
		limitsByVersion[rv] = m
	}

	for k, claims := range grouped {
		sort.Slice(claims, func(i, j int) bool { return claims[i].at.Before(claims[j].at) })
		for i, c := range claims {
			lim, ok := limitsByVersion[c.ruleVersion][c.ruleID]
			if !ok {
				continue
			}
			window := time.Duration(lim.WindowHours) * time.Hour
			count := 0
			for j := i; j >= 0; j-- {
				if c.at.Sub(claims[j].at) < window {
					count++
				} else {
					break
				}
			}
			if count > lim.Count {
				rep.add("claims", fmt.Sprintf("customer %s limit_key %s: %d claims in %dh ending %s exceeds limit %d (rule %s v%d)",
					k.customerID, k.limitKey, count, lim.WindowHours, c.at.UTC().Format(time.RFC3339), lim.Count, c.ruleID, c.ruleVersion))
			}
		}
	}
	return nil
}

func checkRefunds(ctx context.Context, tx pgx.Tx, rep *Report) error {
	// Duplicate unit refund check.
	dupRows, err := tx.Query(ctx, `SELECT order_id, line, unit FROM refund_units GROUP BY order_id, line, unit HAVING COUNT(*) > 1`)
	if err != nil {
		return fmt.Errorf("invariants: refund unit duplicates: %w", err)
	}
	for dupRows.Next() {
		var oid string
		var l, u int
		if err := dupRows.Scan(&oid, &l, &u); err != nil {
			dupRows.Close()
			return err
		}
		rep.add("refunds", fmt.Sprintf("order %s unit (%d,%d) refunded more than once", oid, l, u))
	}
	dupRows.Close()

	// Sum of refund_units.paid == refunds.amount, and refund_units.paid <= order_units.paid.
	rows, err := tx.Query(ctx, `
		SELECT r.refund_id, r.order_id, r.amount, COALESCE(SUM(ru.paid), 0)
		FROM refunds r
		LEFT JOIN refund_units ru ON ru.refund_id = r.refund_id
		GROUP BY r.refund_id, r.order_id, r.amount`)
	if err != nil {
		return fmt.Errorf("invariants: query refunds: %w", err)
	}
	for rows.Next() {
		var rid, oid string
		var amt, sumUnits int64
		if err := rows.Scan(&rid, &oid, &amt, &sumUnits); err != nil {
			rows.Close()
			return err
		}
		rep.RefundsChecked++
		if amt != sumUnits {
			rep.add("refunds", fmt.Sprintf("refund %s (order %s): amount=%d != sum(refund_units.paid)=%d", rid, oid, amt, sumUnits))
		}
	}
	rows.Close()

	// Unit paid mismatch or over-refund.
	badUnits, err := tx.Query(ctx, `
		SELECT ru.refund_id, ru.order_id, ru.line, ru.unit, ru.paid, ou.paid
		FROM refund_units ru
		JOIN order_units ou ON ou.order_id = ru.order_id AND ou.line = ru.line AND ou.unit = ru.unit
		WHERE ru.paid > ou.paid OR ru.paid <> ou.paid`)
	if err != nil {
		return fmt.Errorf("invariants: query refund_units vs order_units: %w", err)
	}
	for badUnits.Next() {
		var rid, oid string
		var l, u int
		var rPaid, oPaid int64
		if err := badUnits.Scan(&rid, &oid, &l, &u, &rPaid, &oPaid); err != nil {
			badUnits.Close()
			return err
		}
		rep.add("refunds", fmt.Sprintf("refund %s (order %s) unit (%d,%d): refund paid=%d != order paid=%d", rid, oid, l, u, rPaid, oPaid))
	}
	badUnits.Close()
	return nil
}

func checkVisits(ctx context.Context, tx pgx.Tx, rep *Report) error {
	rows, err := tx.Query(ctx, `
		WITH actual AS (
			SELECT o.customer_id, q.business_month, COUNT(*)::int AS cnt
			FROM orders o
			JOIN quotes q ON q.quote_id = o.quote_id
			WHERE o.customer_id IS NOT NULL
			GROUP BY o.customer_id, q.business_month
		)
		SELECT COALESCE(v.customer_id, a.customer_id),
		       COALESCE(v.business_month, a.business_month),
		       COALESCE(v.count, -1),
		       COALESCE(a.cnt, 0)
		FROM customer_visits v
		FULL OUTER JOIN actual a ON a.customer_id = v.customer_id AND a.business_month = v.business_month`)
	if err != nil {
		return fmt.Errorf("invariants: query visits: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		var bm time.Time
		var recorded, actual int
		if err := rows.Scan(&cid, &bm, &recorded, &actual); err != nil {
			return fmt.Errorf("invariants: scan visits: %w", err)
		}
		rep.VisitsChecked++
		if recorded != actual {
			rep.add("visits", fmt.Sprintf("customer %s month %s: customer_visits=%d != orders=%d",
				cid, bm.Format("2006-01-02"), recorded, actual))
		}
	}
	return rows.Err()
}

func checkOperations(ctx context.Context, tx pgx.Tx, rep *Report) error {
	rows, err := tx.Query(ctx, `
		SELECT principal_id, scope, idempotency_key, response
		FROM operations
		WHERE state = 'committed'`)
	if err != nil {
		return fmt.Errorf("invariants: query operations: %w", err)
	}
	defer rows.Close()

	type opRow struct {
		principal string
		scope     string
		key       string
		resp      string
	}
	var ops []opRow
	for rows.Next() {
		var r opRow
		if err := rows.Scan(&r.principal, &r.scope, &r.key, &r.resp); err != nil {
			return fmt.Errorf("invariants: scan operation: %w", err)
		}
		ops = append(ops, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, op := range ops {
		rep.OpsChecked++
		var res checkout.Response
		if err := json.Unmarshal([]byte(op.resp), &res); err != nil {
			rep.add("operations", fmt.Sprintf("op (%s, %s, %s): invalid JSON response: %v", op.principal, op.scope, op.key, err))
			continue
		}
		if res.Status == 0 {
			rep.add("operations", fmt.Sprintf("op (%s, %s, %s): missing status in stored response", op.principal, op.scope, op.key))
			continue
		}
		if res.Status != 200 {
			continue
		}
		switch op.scope {
		case "redeem":
			if res.Order == nil || res.Order.OrderID == "" {
				rep.add("operations", fmt.Sprintf("op (%s, redeem, %s): status 200 missing order", op.principal, op.key))
				continue
			}
			var dbTotal int64
			err := tx.QueryRow(ctx, `SELECT total FROM orders WHERE order_id = $1`, res.Order.OrderID).Scan(&dbTotal)
			if err != nil {
				rep.add("operations", fmt.Sprintf("op (%s, redeem, %s): order %s lookup: %v", op.principal, op.key, res.Order.OrderID, err))
			} else if dbTotal != res.Order.Total {
				rep.add("operations", fmt.Sprintf("op (%s, redeem, %s): order %s stored total=%d != db total=%d",
					op.principal, op.key, res.Order.OrderID, res.Order.Total, dbTotal))
			}
		case "refund":
			if res.Refund == nil || res.Refund.RefundID == "" {
				rep.add("operations", fmt.Sprintf("op (%s, refund, %s): status 200 missing refund", op.principal, op.key))
				continue
			}
			var dbAmt int64
			err := tx.QueryRow(ctx, `SELECT amount FROM refunds WHERE refund_id = $1`, res.Refund.RefundID).Scan(&dbAmt)
			if err != nil {
				rep.add("operations", fmt.Sprintf("op (%s, refund, %s): refund %s lookup: %v", op.principal, op.key, res.Refund.RefundID, err))
			} else if dbAmt != res.Refund.Amount {
				rep.add("operations", fmt.Sprintf("op (%s, refund, %s): refund %s stored amount=%d != db amount=%d",
					op.principal, op.key, res.Refund.RefundID, res.Refund.Amount, dbAmt))
			}
		}
	}
	return nil
}

func checkVersionsAndAudit(ctx context.Context, tx pgx.Tx, rep *Report) error {
	// 1. active_pointer names existing versions.
	var apCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM active_pointer ap
		JOIN rule_versions rv ON rv.version_id = ap.rule_version
		JOIN catalog_versions cv ON cv.catalog_version = ap.catalog_version`).Scan(&apCount); err != nil {
		return fmt.Errorf("invariants: active_pointer: %w", err)
	}
	var rawAPCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM active_pointer`).Scan(&rawAPCount); err != nil {
		return fmt.Errorf("invariants: active_pointer raw: %w", err)
	}
	rep.VersionsChecked += rawAPCount
	if apCount != rawAPCount {
		rep.add("versions", "active_pointer references missing rule_version or catalog_version")
	}

	// 2. Epochs strictly increase in publish_requests (ordered by created_at, outcome_epoch).
	pubRows, err := tx.Query(ctx, `
		SELECT publish_id, outcome_epoch
		FROM publish_requests
		WHERE state = 'active'
		ORDER BY outcome_epoch ASC`)
	if err != nil {
		return fmt.Errorf("invariants: publish_requests: %w", err)
	}
	var prevEpoch int64
	var activePubs []string
	for pubRows.Next() {
		var pid string
		var ep int64
		if err := pubRows.Scan(&pid, &ep); err != nil {
			pubRows.Close()
			return err
		}
		rep.VersionsChecked++
		if ep <= prevEpoch {
			rep.add("versions", fmt.Sprintf("publish %s epoch %d does not strictly increase after %d", pid, ep, prevEpoch))
		}
		prevEpoch = ep
		activePubs = append(activePubs, pid)
	}
	pubRows.Close()

	// 3. Retired IDs never return in later rule_versions.
	retRows, err := tx.Query(ctx, `SELECT rule_id, retired_version FROM promotion_ids WHERE retired_at IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("invariants: retired promotion_ids: %w", err)
	}
	type retiredID struct {
		ruleID  string
		version int64
	}
	var retired []retiredID
	for retRows.Next() {
		var r retiredID
		if err := retRows.Scan(&r.ruleID, &r.version); err != nil {
			retRows.Close()
			return err
		}
		retired = append(retired, r)
	}
	retRows.Close()
	if len(retired) > 0 {
		rvRows, err := tx.Query(ctx, `SELECT version_id, canonical FROM rule_versions ORDER BY version_id`)
		if err != nil {
			return fmt.Errorf("invariants: rule_versions for retired check: %w", err)
		}
		type rvDoc struct {
			id   int64
			snap *rules.Snapshot
		}
		var docs []rvDoc
		for rvRows.Next() {
			var id int64
			var canon []byte
			if err := rvRows.Scan(&id, &canon); err != nil {
				rvRows.Close()
				return err
			}
			s, err := rules.Compile(canon)
			if err == nil {
				docs = append(docs, rvDoc{id: id, snap: s})
			}
		}
		rvRows.Close()
		for _, r := range retired {
			for _, d := range docs {
				if d.id <= r.version {
					continue
				}
				for i := 0; i < d.snap.Len(); i++ {
					if d.snap.Rule(i).ID == r.ruleID {
						rep.add("versions", fmt.Sprintf("retired rule_id %s (retired at v%d) returned in rule_version %d", r.ruleID, r.version, d.id))
					}
				}
			}
		}
	}

	// 4. Exactly one audit row per active publish, revoke, and credential change.
	for _, pid := range activePubs {
		var cnt int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE action = 'publish' AND subject LIKE $1`, pid+":%").Scan(&cnt); err != nil {
			return err
		}
		if cnt != 1 {
			rep.add("versions", fmt.Sprintf("active publish %s has %d audit rows, want 1", pid, cnt))
		}
	}

	revRows, err := tx.Query(ctx, `SELECT rule_id FROM revocations`)
	if err != nil {
		return fmt.Errorf("invariants: revocations: %w", err)
	}
	var revIDs []string
	for revRows.Next() {
		var id string
		if err := revRows.Scan(&id); err != nil {
			revRows.Close()
			return err
		}
		revIDs = append(revIDs, id)
	}
	revRows.Close()
	for _, rid := range revIDs {
		var cnt int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE action = 'revoke' AND subject LIKE $1`, rid+":%").Scan(&cnt); err != nil {
			return err
		}
		if cnt != 1 {
			rep.add("versions", fmt.Sprintf("revocation %s has %d audit rows, want 1", rid, cnt))
		}
	}

	credRows, err := tx.Query(ctx, `SELECT credential_id, revoked_at IS NOT NULL FROM credentials`)
	if err != nil {
		return fmt.Errorf("invariants: credentials: %w", err)
	}
	type credInfo struct {
		id      string
		revoked bool
	}
	var creds []credInfo
	for credRows.Next() {
		var c credInfo
		if err := credRows.Scan(&c.id, &c.revoked); err != nil {
			credRows.Close()
			return err
		}
		creds = append(creds, c)
	}
	credRows.Close()
	for _, c := range creds {
		var issueCnt int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE action = 'credential.issue' AND subject LIKE $1`, c.id+" %").Scan(&issueCnt); err != nil {
			return err
		}
		if issueCnt != 1 {
			rep.add("versions", fmt.Sprintf("credential %s has %d issue audit rows, want 1", c.id, issueCnt))
		}
		if c.revoked {
			var revCnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE action = 'credential.revoke' AND subject = $1`, c.id).Scan(&revCnt); err != nil {
				return err
			}
			if revCnt != 1 {
				rep.add("versions", fmt.Sprintf("revoked credential %s has %d revoke audit rows, want 1", c.id, revCnt))
			}
		}
	}
	return nil
}
