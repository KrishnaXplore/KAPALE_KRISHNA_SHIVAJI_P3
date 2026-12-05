package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Checkout SQL (docs/database.md §2–§4). Lock order, always:
// operations row → customers row → quotes row → revocation lock (shared)
// → orders row. Every function here runs inside the caller's transaction.

// revokeLockKey: checkout takes it shared before reading revocations;
// Revoke takes it exclusive before writing one (Phase 5 §3).
const revokeLockKey int64 = 0x70335f7265766f6b // "p3_revok"

// Errors of the checkout transaction.
var (
	// ErrRetryLater: lock_timeout or statement_timeout fired; nothing was
	// committed (503 retry_later).
	ErrRetryLater = errors.New("postgres: retry_later")
	// ErrOperationReused: the idempotency key was used for a different
	// request (422 idempotency_key_reused).
	ErrOperationReused = errors.New("postgres: idempotency key reused with different input")
)

// Classify maps timeouts to ErrRetryLater (other errors are returned as is).
func Classify(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (pe.Code == "55P03" || pe.Code == "57014") { // lock_not_available, query_canceled
		return fmt.Errorf("%w: %s", ErrRetryLater, pe.Message)
	}
	return err
}

// Op identifies one idempotent operation.
type Op struct {
	PrincipalID, Scope, Key, Fingerprint string
}

// OpTx is an open operation transaction.
type OpTx struct {
	pgx.Tx
	Op       Op
	PoolWait time.Duration // waiting for a pooled connection
	OpWait   time.Duration // the operation row insert and lock
}

// BeginOperation opens the transaction and takes the operation row (step
// 1): INSERT … ON CONFLICT DO NOTHING, then SELECT … FOR UPDATE. A
// concurrent attempt with the same key waits here until the first commits
// or rolls back. If the row was committed before, its stored response is
// returned with a nil transaction (or ErrOperationReused when the
// fingerprint differs).
func (db *DB) BeginOperation(ctx context.Context, op Op) (*OpTx, []byte, error) {
	start := time.Now()
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, nil, wrap("operation: acquire", err)
	}
	poolWait := time.Since(start)
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		return nil, nil, wrap("operation: begin", err)
	}
	t := &OpTx{Tx: releasingTx{tx, conn}, Op: op, PoolWait: poolWait}
	opStart := time.Now()
	if _, err := tx.Exec(ctx, `INSERT INTO operations (principal_id, scope, idempotency_key, request_fingerprint)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, op.PrincipalID, op.Scope, op.Key, op.Fingerprint); err != nil {
		t.Rollback(ctx)
		return nil, nil, wrap("operation: insert", Classify(err))
	}
	var fp, state string
	var resp []byte
	if err := tx.QueryRow(ctx, `SELECT request_fingerprint, state, response FROM operations
		WHERE principal_id = $1 AND scope = $2 AND idempotency_key = $3 FOR UPDATE`,
		op.PrincipalID, op.Scope, op.Key).Scan(&fp, &state, &resp); err != nil {
		t.Rollback(ctx)
		return nil, nil, wrap("operation: lock", Classify(err))
	}
	t.OpWait = time.Since(opStart)
	if fp != op.Fingerprint {
		t.Rollback(ctx)
		return nil, nil, ErrOperationReused
	}
	if state == "committed" {
		t.Rollback(ctx)
		return nil, resp, nil
	}
	return t, nil, nil
}

// releasingTx returns its connection to the pool when it ends.
type releasingTx struct {
	pgx.Tx
	conn interface{ Release() }
}

func (t releasingTx) Commit(ctx context.Context) error {
	err := t.Tx.Commit(ctx)
	t.conn.Release()
	return err
}

func (t releasingTx) Rollback(ctx context.Context) error {
	err := t.Tx.Rollback(ctx)
	if !errors.Is(err, pgx.ErrTxClosed) {
		t.conn.Release()
	}
	return err
}

// Rollback ends the transaction (a no-op after Commit).
func (t *OpTx) Rollback(ctx context.Context) {
	t.Tx.Rollback(context.Background()) //nolint:errcheck // rollback after failure
}

// Finish stores the response on the operation row and commits.
func (t *OpTx) Finish(ctx context.Context, response []byte) error {
	if _, err := t.Exec(ctx, `UPDATE operations SET state = 'committed', response = $4
		WHERE principal_id = $1 AND scope = $2 AND idempotency_key = $3`,
		t.Op.PrincipalID, t.Op.Scope, t.Op.Key, string(response)); err != nil {
		t.Rollback(ctx)
		return wrap("operation: store response", Classify(err))
	}
	if err := t.Commit(ctx); err != nil {
		return wrap("operation: commit", Classify(err))
	}
	return nil
}

// Customer is a locked customer row.
type Customer struct {
	Revision int64
	Segments []string
}

// InsertCustomer creates the customer row if missing (step 2, first
// statement; LockCustomer locks it in the next one).
func (t *OpTx) InsertCustomer(ctx context.Context, customerID string) error {
	_, err := t.Exec(ctx, `INSERT INTO customers (customer_id) VALUES ($1) ON CONFLICT DO NOTHING`, customerID)
	return wrap("customer: insert", Classify(err))
}

// LockCustomer locks the customer row (step 2, after InsertCustomer).
func (t *OpTx) LockCustomer(ctx context.Context, customerID string) (Customer, error) {
	var c Customer
	err := t.QueryRow(ctx, `SELECT revision, segments FROM customers WHERE customer_id = $1 FOR UPDATE`, customerID).Scan(&c.Revision, &c.Segments)
	return c, wrap("customer: lock", Classify(err))
}

// LockQuote locks a quote (step 3; ErrNotFound if none).
func (t *OpTx) LockQuote(ctx context.Context, quoteID string) (*QuoteRow, error) {
	q, err := scanQuote(t.QueryRow(ctx, `SELECT `+quoteCols+` FROM quotes WHERE quote_id = $1 FOR UPDATE`, quoteID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: quote %s", ErrNotFound, quoteID)
	}
	return q, wrap("quote: lock", Classify(err))
}

// QuoteOwner is who a quote belongs to and where it was priced, read
// without locking for the authorisation check that precedes the locks
// (the columns are write-once).
type QuoteOwner struct {
	Scope, CustomerID, Branch, Channel string
}

// QuoteOwner reads a quote's owner fields (ErrNotFound if none).
func (db *DB) QuoteOwner(ctx context.Context, quoteID string) (QuoteOwner, error) {
	var o QuoteOwner
	err := db.Pool.QueryRow(ctx, `SELECT caller_scope, coalesce(customer_id, ''), branch, channel FROM quotes WHERE quote_id = $1`, quoteID).
		Scan(&o.Scope, &o.CustomerID, &o.Branch, &o.Channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, fmt.Errorf("%w: quote %s", ErrNotFound, quoteID)
	}
	return o, wrap("quote owner", err)
}

// Now is clock_timestamp(): real time after the locks, not the
// transaction start.
func (t *OpTx) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := t.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), wrap("clock", Classify(err))
}

// LockRevocationsShared takes the revocation lock shared and reads the
// revoked rule IDs (sorted). A revocation committed before it is seen; one
// waiting for it commits after this transaction.
func (t *OpTx) LockRevocationsShared(ctx context.Context) ([]string, time.Duration, error) {
	start := time.Now()
	if _, err := t.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, revokeLockKey); err != nil {
		return nil, 0, wrap("revocation lock", Classify(err))
	}
	wait := time.Since(start)
	rows, err := t.Query(ctx, `SELECT rule_id FROM revocations ORDER BY rule_id`)
	if err != nil {
		return nil, wait, wrap("revocations", Classify(err))
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, wait, wrap("revocations", Classify(err))
}

// MaxClaimHistory is the longest supported limit window (8,784 h,
// rules.MaxLimitWindowHours): claims older than it never count.
const MaxClaimHistory = 8784 * time.Hour

// Facts is a customer's authoritative facts at a point in time.
type Facts struct {
	Revision int64
	Segments []string
	Visits   map[time.Time]int64    // business month (UTC date) → committed orders
	Claims   map[string][]time.Time // limit_key → claim times newer than at − MaxClaimHistory, ascending
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// readFacts reads visits for months and claims within MaxClaimHistory of at.
func readFacts(ctx context.Context, q queryer, customerID string, months []time.Time, at time.Time) (Facts, error) {
	f := Facts{Visits: map[time.Time]int64{}, Claims: map[string][]time.Time{}}
	for _, m := range months {
		f.Visits[m] = 0
	}
	rows, err := q.Query(ctx, `SELECT business_month, count FROM customer_visits WHERE customer_id = $1 AND business_month = ANY($2)`, customerID, months)
	if err != nil {
		return f, Classify(err)
	}
	for rows.Next() {
		var m time.Time
		var n int64
		if err := rows.Scan(&m, &n); err != nil {
			return f, err
		}
		f.Visits[m.UTC()] = n
	}
	if err := rows.Err(); err != nil {
		return f, Classify(err)
	}
	rows, err = q.Query(ctx, `SELECT limit_key, redeemed_at FROM redemption_events
		WHERE customer_id = $1 AND redeemed_at > $2 ORDER BY limit_key, redeemed_at`, customerID, at.Add(-MaxClaimHistory))
	if err != nil {
		return f, Classify(err)
	}
	for rows.Next() {
		var k string
		var ts time.Time
		if err := rows.Scan(&k, &ts); err != nil {
			return f, err
		}
		f.Claims[k] = append(f.Claims[k], ts.UTC())
	}
	return f, Classify(rows.Err())
}

// ReadFacts reads the locked customer's visits and claims (step 5).
func (t *OpTx) ReadFacts(ctx context.Context, customerID string, c Customer, month, at time.Time) (Facts, error) {
	f, err := readFacts(ctx, t, customerID, []time.Time{month}, at)
	f.Revision, f.Segments = c.Revision, c.Segments
	return f, wrap("facts", err)
}

// Order is a stored order.
type Order struct {
	OrderID, QuoteID, CustomerID, PrincipalID string
	Total                                     int64
	RedeemedAt                                time.Time
	Units                                     []OrderUnit
}

// OrderUnit is one unit of an order with its stored paid amount.
type OrderUnit struct {
	Line, Unit int
	Paid       int64
}

// OrderForQuote returns the order of a redeemed quote (ErrNotFound if none).
func (t *OpTx) OrderForQuote(ctx context.Context, quoteID string) (*Order, error) {
	var id string
	err := t.QueryRow(ctx, `SELECT order_id FROM orders WHERE quote_id = $1`, quoteID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, wrap("order for quote", Classify(err))
	}
	return t.LockOrder(ctx, id)
}

// LockOrder locks an order and reads its units (ErrNotFound if none).
func (t *OpTx) LockOrder(ctx context.Context, orderID string) (*Order, error) {
	var o Order
	err := t.QueryRow(ctx, `SELECT order_id, quote_id, coalesce(customer_id, ''), principal_id, total, redeemed_at FROM orders WHERE order_id = $1 FOR UPDATE`, orderID).
		Scan(&o.OrderID, &o.QuoteID, &o.CustomerID, &o.PrincipalID, &o.Total, &o.RedeemedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: order %s", ErrNotFound, orderID)
	}
	if err != nil {
		return nil, wrap("order: lock", Classify(err))
	}
	o.RedeemedAt = o.RedeemedAt.UTC()
	rows, err := t.Query(ctx, `SELECT line, unit, paid FROM order_units WHERE order_id = $1 ORDER BY line, unit`, orderID)
	if err != nil {
		return nil, wrap("order units", Classify(err))
	}
	o.Units, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (OrderUnit, error) {
		var u OrderUnit
		return u, r.Scan(&u.Line, &u.Unit, &u.Paid)
	})
	return &o, wrap("order units", Classify(err))
}

// InsertQuote writes a revised or fresh quote in this transaction.
func (t *OpTx) InsertQuote(ctx context.Context, q *QuoteRow) error {
	return insertQuoteTx(ctx, t.Tx, q)
}

// Claim is one customer-limit claim of an order.
type Claim struct{ LimitKey, RuleID string }

// Redemption is everything a successful redeem writes (step 7).
type Redemption struct {
	Order         Order
	Claims        []Claim   // one per limit_key
	BusinessMonth time.Time // visit month (UTC date)
}

// Redeem writes the order, its units, claims, visit and revision bump,
// marks the quote redeemed and notifies replicas. It returns the new
// customer revision (0 for anonymous orders).
func (t *OpTx) Redeem(ctx context.Context, r Redemption) (int64, error) {
	o := r.Order
	var customer any
	if o.CustomerID != "" {
		customer = o.CustomerID
	}
	if _, err := t.Exec(ctx, `INSERT INTO orders (order_id, quote_id, customer_id, total, principal_id, redeemed_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		o.OrderID, o.QuoteID, customer, o.Total, o.PrincipalID, o.RedeemedAt); err != nil {
		return 0, wrap("order", Classify(err))
	}
	units := make([][]any, len(o.Units))
	for i, u := range o.Units {
		units[i] = []any{o.OrderID, u.Line, u.Unit, u.Paid}
	}
	if _, err := t.CopyFrom(ctx, pgx.Identifier{"order_units"}, []string{"order_id", "line", "unit", "paid"}, pgx.CopyFromRows(units)); err != nil {
		return 0, wrap("order units", Classify(err))
	}
	if _, err := t.Exec(ctx, `UPDATE quotes SET status = 'redeemed' WHERE quote_id = $1`, o.QuoteID); err != nil {
		return 0, wrap("quote redeemed", Classify(err))
	}
	if o.CustomerID == "" {
		return 0, nil
	}
	for _, c := range r.Claims {
		if _, err := t.Exec(ctx, `INSERT INTO redemption_events (order_id, customer_id, limit_key, rule_id, redeemed_at) VALUES ($1, $2, $3, $4, $5)`,
			o.OrderID, o.CustomerID, c.LimitKey, c.RuleID, o.RedeemedAt); err != nil {
			return 0, wrap("claim", Classify(err))
		}
	}
	if _, err := t.Exec(ctx, `INSERT INTO customer_visits (customer_id, business_month, count) VALUES ($1, $2, 1)
		ON CONFLICT (customer_id, business_month) DO UPDATE SET count = customer_visits.count + 1`, o.CustomerID, r.BusinessMonth); err != nil {
		return 0, wrap("visit", Classify(err))
	}
	var rev int64
	if err := t.QueryRow(ctx, `UPDATE customers SET revision = revision + 1 WHERE customer_id = $1 RETURNING revision`, o.CustomerID).Scan(&rev); err != nil {
		return 0, wrap("revision", Classify(err))
	}
	if _, err := t.Exec(ctx, `SELECT pg_notify('customer_changed', $1)`, NotifyPayload(o.CustomerID, rev, o.RedeemedAt)); err != nil {
		return 0, wrap("notify", Classify(err))
	}
	return rev, nil
}

// NotifyPayload is the customer_changed payload: customer ID, revision
// and the change's time in Unix microseconds, colon-separated (the ID may
// itself contain colons; parse from the right).
func NotifyPayload(customerID string, rev int64, at time.Time) string {
	return fmt.Sprintf("%s:%d:%d", customerID, rev, at.UnixMicro())
}

// RefundedUnits returns which of an order's units are already refunded.
func (t *OpTx) RefundedUnits(ctx context.Context, orderID string) (map[[2]int]bool, error) {
	rows, err := t.Query(ctx, `SELECT line, unit FROM refund_units WHERE order_id = $1`, orderID)
	if err != nil {
		return nil, wrap("refunded units", Classify(err))
	}
	out := map[[2]int]bool{}
	for rows.Next() {
		var l, u int
		if err := rows.Scan(&l, &u); err != nil {
			return nil, err
		}
		out[[2]int{l, u}] = true
	}
	return out, wrap("refunded units", Classify(rows.Err()))
}

// InsertRefund writes a refund and its units (the refund_units primary
// key rejects a unit refunded twice).
func (t *OpTx) InsertRefund(ctx context.Context, refundID, orderID, principalID string, amount int64, units []OrderUnit) error {
	if _, err := t.Exec(ctx, `INSERT INTO refunds (refund_id, order_id, amount, principal_id) VALUES ($1, $2, $3, $4)`,
		refundID, orderID, amount, principalID); err != nil {
		return wrap("refund", Classify(err))
	}
	rows := make([][]any, len(units))
	for i, u := range units {
		rows[i] = []any{orderID, u.Line, u.Unit, refundID, u.Paid}
	}
	_, err := t.CopyFrom(ctx, pgx.Identifier{"refund_units"}, []string{"order_id", "line", "unit", "refund_id", "paid"}, pgx.CopyFromRows(rows))
	return wrap("refund units", Classify(err))
}

// OrderPrincipal reads an order's redeeming principal and its quote's
// branch, for authorisation before locks (orders and quotes are write-once;
// ErrNotFound if none).
func (db *DB) OrderPrincipal(ctx context.Context, orderID string) (principal, branch string, err error) {
	err = db.Pool.QueryRow(ctx, `SELECT o.principal_id, q.branch FROM orders o JOIN quotes q USING (quote_id) WHERE o.order_id = $1`, orderID).Scan(&principal, &branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("%w: order %s", ErrNotFound, orderID)
	}
	return principal, branch, wrap("order principal", err)
}

// RevokeLocked records a revocation under the exclusive revocation lock,
// so it waits for checkouts holding the lock shared and every later
// checkout sees it. It returns the time spent waiting for the lock.
func (db *DB) RevokeLocked(ctx context.Context, ruleID, by, reason string) (time.Duration, error) {
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		return 0, wrap("revoke: begin", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	start := time.Now()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, revokeLockKey); err != nil {
		return 0, wrap("revoke: lock", Classify(err))
	}
	wait := time.Since(start)
	tag, err := tx.Exec(ctx, `INSERT INTO revocations (rule_id, revoked_at, revoked_by, reason) VALUES ($1, clock_timestamp(), $2, $3)
		ON CONFLICT (rule_id) DO NOTHING`, ruleID, by, reason)
	if err != nil {
		return wait, wrap("revoke", Classify(err))
	}
	if tag.RowsAffected() == 1 { // a repeated revoke is a no-op: one audit row per revocation
		if _, err := tx.Exec(ctx, `INSERT INTO audit_log (actor, action, subject) VALUES ($1, 'revoke', $2)`, by, ruleID+": "+reason); err != nil {
			return wait, wrap("revoke: audit", Classify(err))
		}
	}
	return wait, wrap("revoke: commit", Classify(tx.Commit(ctx)))
}

// CustomerSnapshot reads one customer's facts in a read-only REPEATABLE
// READ transaction (one consistent snapshot): revision, segments, visits
// for months, claims. A customer without a row has revision 0 and no
// facts (a known empty history).
func (db *DB) CustomerSnapshot(ctx context.Context, customerID string, months []time.Time, at time.Time) (Facts, error) {
	tx, err := db.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Facts{}, wrap("snapshot: begin", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	var f Facts
	err = tx.QueryRow(ctx, `SELECT revision, segments FROM customers WHERE customer_id = $1`, customerID).Scan(&f.Revision, &f.Segments)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return f, wrap("snapshot: customer", err)
	}
	rest, err := readFacts(ctx, tx, customerID, months, at)
	if err != nil {
		return f, wrap("snapshot", err)
	}
	f.Visits, f.Claims = rest.Visits, rest.Claims
	return f, nil
}

// Revisions reads the current revision of each listed customer (missing
// customers are absent).
func (db *DB) Revisions(ctx context.Context, ids []string) (map[string]int64, error) {
	rows, err := db.Pool.Query(ctx, `SELECT customer_id, revision FROM customers WHERE customer_id = ANY($1)`, ids)
	if err != nil {
		return nil, wrap("revisions", err)
	}
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var r int64
		if err := rows.Scan(&id, &r); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, wrap("revisions", rows.Err())
}
