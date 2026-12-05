package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// QuoteRow is one quotes row: the saved inputs and outputs of a quote
// (docs/database.md §1). JSON columns are raw bytes; internal/quotes owns
// their encoding.
type QuoteRow struct {
	QuoteID, CallerScope, RequestID, Fingerprint string
	RuleVersion, CatalogVersion                  int64
	SemanticsVersion, SearchVersion, WorkBudget  int
	Status                                       string
	Branch, Channel, CustomerID                  string // CustomerID "" is anonymous (NULL)
	EvaluatedAt                                  time.Time
	Timezone                                     string
	BusinessWeekday, BusinessMinute              int
	BusinessDate, BusinessMonth                  time.Time
	Lines                                        []byte // JSON
	FactsAvailable                               bool
	Facts                                        []byte // JSON; nil when unavailable
	FactsRevision                                int64
	Revoked                                      []string
	RedeemBy                                     time.Time
	Gross, ItemDiscount, OrderDiscount, Total    int64
	Allocations                                  []byte // JSON
	Applied                                      []byte // JSON: applied rules with counts
	Trace                                        []byte
	TraceHash                                    string
}

// WriteTiming splits a quote write: waiting for a pooled connection, then
// the statements until the durable commit.
type WriteTiming struct{ PoolWait, Write time.Duration }

// ErrFingerprint reports a reused (caller scope, request ID) with different
// input (422 idempotency_key_reused).
var ErrFingerprint = errors.New("postgres: request ID reused with different input")

const quoteCols = `quote_id, caller_scope, request_id, request_fingerprint, rule_version, catalog_version,
	semantics_version, search_version, work_budget, status, branch, channel, coalesce(customer_id, ''),
	evaluated_at, timezone, business_weekday, business_minute, business_date, business_month,
	lines, facts_available, facts, coalesce(facts_revision, 0), revoked, redeem_by,
	gross, item_discount, order_discount, total, allocations, trace, trace_hash, applied`

func scanQuote(row pgx.Row) (*QuoteRow, error) {
	var q QuoteRow
	var wd, min int16
	err := row.Scan(&q.QuoteID, &q.CallerScope, &q.RequestID, &q.Fingerprint, &q.RuleVersion, &q.CatalogVersion,
		&q.SemanticsVersion, &q.SearchVersion, &q.WorkBudget, &q.Status, &q.Branch, &q.Channel, &q.CustomerID,
		&q.EvaluatedAt, &q.Timezone, &wd, &min, &q.BusinessDate, &q.BusinessMonth,
		&q.Lines, &q.FactsAvailable, &q.Facts, &q.FactsRevision, &q.Revoked, &q.RedeemBy,
		&q.Gross, &q.ItemDiscount, &q.OrderDiscount, &q.Total, &q.Allocations, &q.Trace, &q.TraceHash, &q.Applied)
	q.BusinessWeekday, q.BusinessMinute = int(wd), int(min)
	q.EvaluatedAt, q.RedeemBy = q.EvaluatedAt.UTC(), q.RedeemBy.UTC()
	return &q, err
}

// InsertQuote writes q once. One INSERT … ON CONFLICT (caller_scope,
// request_id) DO NOTHING; if it loses to an earlier or concurrent insert, a
// following READ COMMITTED statement reads the existing row, whose
// fingerprint must match (else ErrFingerprint). It returns the stored row
// (q itself when inserted) and whether this call inserted it.
func (db *DB) InsertQuote(ctx context.Context, q *QuoteRow) (*QuoteRow, bool, WriteTiming, error) {
	var tm WriteTiming
	start := time.Now()
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, false, tm, wrap("insert quote: acquire", err)
	}
	defer conn.Release()
	acquired := time.Now()
	tm.PoolWait = acquired.Sub(start)

	var id string
	err = conn.QueryRow(ctx, insertQuoteSQL+` ON CONFLICT (caller_scope, request_id) DO NOTHING RETURNING quote_id`, quoteArgs(q)...).Scan(&id)
	if err == nil {
		tm.Write = time.Since(acquired)
		stored := *q
		stored.Status = "open"
		return &stored, true, tm, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		tm.Write = time.Since(acquired)
		return nil, false, tm, wrap("insert quote", err)
	}
	// Lost the race (or a retry): the existing row, read in a new statement.
	existing, err := readQuoteRequest(ctx, conn, q.CallerScope, q.RequestID, q.Fingerprint)
	tm.Write = time.Since(acquired)
	return existing, false, tm, err
}

// QuoteByRequest finds a saved quote and checks its request fingerprint.
func (db *DB) QuoteByRequest(ctx context.Context, scope, requestID, fingerprint string) (*QuoteRow, error) {
	return readQuoteRequest(ctx, db.Pool, scope, requestID, fingerprint)
}

func readQuoteRequest(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, scope, requestID, fingerprint string) (*QuoteRow, error) {
	existing, err := scanQuote(db.QueryRow(ctx, `SELECT `+quoteCols+` FROM quotes WHERE caller_scope = $1 AND request_id = $2`, scope, requestID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, wrap("read quote by request", err)
	}
	if existing.Fingerprint != fingerprint {
		return nil, fmt.Errorf("%w: %s/%s", ErrFingerprint, scope, requestID)
	}
	return existing, nil
}

// Quote reads a quote by ID (ErrNotFound if none).
func (db *DB) Quote(ctx context.Context, quoteID string) (*QuoteRow, error) {
	q, err := scanQuote(db.Pool.QueryRow(ctx, `SELECT `+quoteCols+` FROM quotes WHERE quote_id = $1`, quoteID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: quote %s", ErrNotFound, quoteID)
	}
	return q, wrap("quote", err)
}

const insertQuoteSQL = `INSERT INTO quotes (quote_id, caller_scope, request_id, request_fingerprint, rule_version, catalog_version,
	semantics_version, search_version, work_budget, branch, channel, customer_id,
	evaluated_at, timezone, business_weekday, business_minute, business_date, business_month,
	lines, facts_available, facts, facts_revision, revoked, redeem_by,
	gross, item_discount, order_discount, total, allocations, trace, trace_hash, applied)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
	        $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32)`

func quoteArgs(q *QuoteRow) []any {
	var customer, facts, factsRev any
	if q.CustomerID != "" {
		customer = q.CustomerID
	}
	if q.FactsAvailable {
		facts, factsRev = string(q.Facts), q.FactsRevision
	}
	revoked := q.Revoked
	if revoked == nil {
		revoked = []string{}
	}
	applied := q.Applied
	if applied == nil {
		applied = []byte("[]")
	}
	return []any{q.QuoteID, q.CallerScope, q.RequestID, q.Fingerprint, q.RuleVersion, q.CatalogVersion,
		q.SemanticsVersion, q.SearchVersion, q.WorkBudget, q.Branch, q.Channel, customer,
		q.EvaluatedAt, q.Timezone, int16(q.BusinessWeekday), int16(q.BusinessMinute), q.BusinessDate, q.BusinessMonth,
		string(q.Lines), q.FactsAvailable, facts, factsRev, revoked, q.RedeemBy,
		q.Gross, q.ItemDiscount, q.OrderDiscount, q.Total, string(q.Allocations), q.Trace, q.TraceHash, string(applied)}
}

// insertQuoteTx writes a quote inside a caller's transaction (checkout's
// revised and fresh quotes commit with the operation outcome).
func insertQuoteTx(ctx context.Context, tx pgx.Tx, q *QuoteRow) error {
	_, err := tx.Exec(ctx, insertQuoteSQL, quoteArgs(q)...)
	return wrap("insert quote", err)
}
