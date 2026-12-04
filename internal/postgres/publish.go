package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"p3/internal/catalog"
)

// activateLockKey serialises activations (transaction-level advisory lock):
// the active pointer and the promotion ID registry change together.
const activateLockKey int64 = 0x70335f6163746976 // "p3_activ"

// Publish errors.
var (
	ErrStaleEpoch     = errors.New("postgres: prepare is stale: the active epoch changed since it was prepared")
	ErrIncompletePair = errors.New("postgres: first activation needs both a rule set and a catalog")
	ErrNoActive       = errors.New("postgres: no active version")
	ErrNotFound       = errors.New("postgres: not found")
)

// RuleKey is one rule of a rule version as the ID registry sees it.
type RuleKey struct {
	Index    int // position in the submitted document (for error paths)
	RuleID   string
	LimitKey string
}

// HistoryViolation is one rule that breaks the ID registry.
type HistoryViolation struct {
	RuleKey
	Kind     string // "retired" | "limit_key_changed"
	Previous string // previous limit_key (limit_key_changed)
}

// HistoryError lists every violation.
type HistoryError struct{ Violations []HistoryViolation }

func (e *HistoryError) Error() string {
	var parts []string
	for _, v := range e.Violations {
		switch v.Kind {
		case "retired":
			parts = append(parts, fmt.Sprintf("/rules/%d/id: %q was retired and cannot be reused", v.Index, v.RuleID))
		default:
			parts = append(parts, fmt.Sprintf("/rules/%d/limit_key: limit_key of %s is %q in earlier versions and cannot change", v.Index, v.RuleID, v.Previous))
		}
	}
	return "promotion ID history: " + strings.Join(parts, "; ")
}

// Active is the durable active pointer.
type Active struct {
	RuleVersion, CatalogVersion, Epoch int64
}

// ActivePointer reads the durable pointer (ErrNoActive before the first
// activation). Recovery reads it before admitting requests.
func (db *DB) ActivePointer(ctx context.Context) (Active, error) {
	var a Active
	err := db.Pool.QueryRow(ctx, `SELECT rule_version, catalog_version, epoch FROM active_pointer WHERE id = 1`).
		Scan(&a.RuleVersion, &a.CatalogVersion, &a.Epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNoActive
	}
	return a, wrap("active pointer", err)
}

// RuleVersion returns a stored rule version's canonical bytes and checksum.
func (db *DB) RuleVersion(ctx context.Context, id int64) (canonical []byte, checksum string, err error) {
	err = db.Pool.QueryRow(ctx, `SELECT canonical, checksum FROM rule_versions WHERE version_id = $1`, id).Scan(&canonical, &checksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", fmt.Errorf("%w: rule version %d", ErrNotFound, id)
	}
	return canonical, checksum, wrap("rule version", err)
}

// CatalogVersion returns a stored catalog version's canonical bytes and
// checksum.
func (db *DB) CatalogVersion(ctx context.Context, id int64) (canonical []byte, checksum string, err error) {
	err = db.Pool.QueryRow(ctx, `SELECT canonical, checksum FROM catalog_versions WHERE catalog_version = $1`, id).Scan(&canonical, &checksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", fmt.Errorf("%w: catalog version %d", ErrNotFound, id)
	}
	return canonical, checksum, wrap("catalog version", err)
}

// CheckHistory reports the registry violations of a rule version without
// locking (the early check at prepare; activation rechecks under its lock).
func (db *DB) CheckHistory(ctx context.Context, keys []RuleKey) error {
	return checkHistory(ctx, db.Pool, keys, false)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func checkHistory(ctx context.Context, q querier, keys []RuleKey, lock bool) error {
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.RuleID
	}
	sql := `SELECT rule_id, limit_key, retired_at IS NOT NULL FROM promotion_ids WHERE rule_id = ANY($1)`
	if lock {
		sql += ` ORDER BY rule_id FOR UPDATE`
	}
	rows, err := q.Query(ctx, sql, ids)
	if err != nil {
		return wrap("check history", err)
	}
	type reg struct {
		limitKey string
		retired  bool
	}
	known := map[string]reg{}
	for rows.Next() {
		var id string
		var r reg
		if err := rows.Scan(&id, &r.limitKey, &r.retired); err != nil {
			return wrap("check history", err)
		}
		known[id] = r
	}
	if err := rows.Err(); err != nil {
		return wrap("check history", err)
	}
	var he HistoryError
	for _, k := range keys {
		r, ok := known[k.RuleID]
		switch {
		case !ok:
		case r.retired:
			he.Violations = append(he.Violations, HistoryViolation{RuleKey: k, Kind: "retired"})
		case r.limitKey != k.LimitKey:
			he.Violations = append(he.Violations, HistoryViolation{RuleKey: k, Kind: "limit_key_changed", Previous: r.limitKey})
		}
	}
	if len(he.Violations) > 0 {
		return &he
	}
	return nil
}

// PublishRecord is one publish_requests row.
type PublishRecord struct {
	PublishID, RequestedBy, Fingerprint string
	ExpectedEpoch                       int64
	RuleVersion, CatalogVersion         int64 // 0: side not changed
	State                               string
	Outcome                             Active // state active
	Error                               string // state failed
}

const publishCols = `publish_id, requested_by, payload_fingerprint, expected_epoch,
	coalesce(rule_version, 0), coalesce(catalog_version, 0), state,
	coalesce(outcome_rule_version, 0), coalesce(outcome_catalog_version, 0), coalesce(outcome_epoch, 0), coalesce(error, '')`

func scanPublish(row pgx.Row) (PublishRecord, error) {
	var r PublishRecord
	err := row.Scan(&r.PublishID, &r.RequestedBy, &r.Fingerprint, &r.ExpectedEpoch, &r.RuleVersion, &r.CatalogVersion,
		&r.State, &r.Outcome.RuleVersion, &r.Outcome.CatalogVersion, &r.Outcome.Epoch, &r.Error)
	return r, err
}

// Publish returns a publish request (ErrNotFound if none).
func (db *DB) Publish(ctx context.Context, publishID string) (PublishRecord, error) {
	r, err := scanPublish(db.Pool.QueryRow(ctx, `SELECT `+publishCols+` FROM publish_requests WHERE publish_id = $1`, publishID))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, wrap("publish", err)
}

// PrepareInput is a validated publish: a rule version, a catalog, or both.
type PrepareInput struct {
	PublishID, RequestedBy, Fingerprint string
	Rules                               *RuleVersionInput // nil: rules unchanged
	Catalog                             *catalog.Catalog  // nil: catalog unchanged
}

// RuleVersionInput is a compiled rule version to store.
type RuleVersionInput struct {
	Checksum      string
	SchemaVersion int
	Canonical     []byte
}

// Prepare stores the new version(s) and a prepared request carrying the
// active epoch it was prepared against, in one transaction. If the
// publish_id already exists, nothing is stored and the existing record is
// returned with existed = true (the caller compares fingerprints).
func (db *DB) Prepare(ctx context.Context, in PrepareInput) (rec PublishRecord, existed bool, err error) {
	if in.Rules == nil && in.Catalog == nil {
		return rec, false, errors.New("postgres: prepare: nothing to publish")
	}
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		return rec, false, wrap("prepare: begin", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	var epoch int64
	switch err := tx.QueryRow(ctx, `SELECT epoch FROM active_pointer WHERE id = 1`).Scan(&epoch); {
	case errors.Is(err, pgx.ErrNoRows):
		epoch = 0
	case err != nil:
		return rec, false, wrap("prepare: epoch", err)
	}
	var ruleV, catV *int64
	if in.Rules != nil {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO rule_versions (checksum, schema_version, canonical) VALUES ($1, $2, $3) RETURNING version_id`,
			in.Rules.Checksum, in.Rules.SchemaVersion, in.Rules.Canonical).Scan(&id); err != nil {
			return rec, false, wrap("prepare: rule version", err)
		}
		ruleV = &id
	}
	if in.Catalog != nil {
		id, err := insertCatalog(ctx, tx, in.Catalog)
		if err != nil {
			return rec, false, err
		}
		catV = &id
	}
	tag, err := tx.Exec(ctx, `INSERT INTO publish_requests (publish_id, requested_by, payload_fingerprint, expected_epoch, rule_version, catalog_version)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (publish_id) DO NOTHING`,
		in.PublishID, in.RequestedBy, in.Fingerprint, epoch, ruleV, catV)
	if err != nil {
		return rec, false, wrap("prepare: request", err)
	}
	if tag.RowsAffected() == 0 { // the same publish_id exists: keep nothing of this attempt
		tx.Rollback(ctx) //nolint:errcheck
		rec, err := db.Publish(ctx, in.PublishID)
		return rec, true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return rec, false, wrap("prepare: commit", err)
	}
	rec, err = db.Publish(ctx, in.PublishID)
	return rec, false, err
}

func insertCatalog(ctx context.Context, tx pgx.Tx, c *catalog.Catalog) (int64, error) {
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO catalog_versions (checksum, schema_version, timezone, canonical) VALUES ($1, $2, $3, $4) RETURNING catalog_version`,
		c.Checksum(), catalog.SchemaVersion, c.Timezone(), c.Canonical()).Scan(&id); err != nil {
		return 0, wrap("prepare: catalog version", err)
	}
	entries := c.Entries()
	items := make([][]any, len(entries))
	var prices [][]any
	for i, e := range entries {
		attrs := make([][2]string, len(e.Item.Attrs))
		for j, a := range e.Item.Attrs {
			attrs[j] = [2]string{a.Name, a.Value}
		}
		aj, _ := json.Marshal(attrs)
		tags := e.Item.Tags
		if tags == nil {
			tags = []string{}
		}
		items[i] = []any{id, e.Item.SKU, e.Item.Category, e.Item.Brand, tags, string(aj)}
		for _, p := range e.Prices {
			prices = append(prices, []any{id, p.Branch, e.Item.SKU, p.Amount})
		}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_items"}, []string{"catalog_version", "sku", "category", "brand", "tags", "attrs"}, pgx.CopyFromRows(items)); err != nil {
		return 0, wrap("prepare: catalog items", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_prices"}, []string{"catalog_version", "branch_id", "sku", "unit_price"}, pgx.CopyFromRows(prices)); err != nil {
		return 0, wrap("prepare: catalog prices", err)
	}
	return id, nil
}

// FailPublish marks a prepared request failed (a no-op if it is no longer
// prepared). The active pointer is untouched.
func (db *DB) FailPublish(ctx context.Context, publishID, reason string) error {
	_, err := db.Pool.Exec(ctx, `UPDATE publish_requests SET state = 'failed', error = $2, updated_at = now() WHERE publish_id = $1 AND state = 'prepared'`,
		publishID, reason)
	return wrap("fail publish", err)
}

// Activate commits a prepared request in one transaction (docs/database.md
// §5 step 3): under the activation lock it locks the request and the
// pointer; a completed request returns its recorded outcome; otherwise the
// expected epoch must still be the active one (ErrStaleEpoch), the rules
// side is rechecked against the ID registry (*HistoryError), new IDs are
// registered and dropped ones retired, and the pointer (version pair,
// epoch + 1), the outcome and an audit entry commit together. keys are the
// new rule version's rules (nil when the rules side is unchanged).
func (db *DB) Activate(ctx context.Context, publishID string, keys []RuleKey) (PublishRecord, error) {
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		return PublishRecord{}, wrap("activate: begin", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, activateLockKey); err != nil {
		return PublishRecord{}, wrap("activate: lock", err)
	}
	rec, err := scanPublish(tx.QueryRow(ctx, `SELECT `+publishCols+` FROM publish_requests WHERE publish_id = $1 FOR UPDATE`, publishID))
	if errors.Is(err, pgx.ErrNoRows) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, wrap("activate: request", err)
	}
	if rec.State != "prepared" {
		return rec, nil // a completed request: its recorded outcome
	}
	var cur Active
	switch err := tx.QueryRow(ctx, `SELECT rule_version, catalog_version, epoch FROM active_pointer WHERE id = 1 FOR UPDATE`).
		Scan(&cur.RuleVersion, &cur.CatalogVersion, &cur.Epoch); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return rec, wrap("activate: pointer", err)
	}
	if cur.Epoch != rec.ExpectedEpoch {
		return rec, fmt.Errorf("%w (prepared at %d, active %d)", ErrStaleEpoch, rec.ExpectedEpoch, cur.Epoch)
	}
	next := Active{RuleVersion: cur.RuleVersion, CatalogVersion: cur.CatalogVersion, Epoch: cur.Epoch + 1}
	if rec.RuleVersion != 0 {
		next.RuleVersion = rec.RuleVersion
	}
	if rec.CatalogVersion != 0 {
		next.CatalogVersion = rec.CatalogVersion
	}
	if next.RuleVersion == 0 || next.CatalogVersion == 0 {
		return rec, ErrIncompletePair
	}
	if rec.RuleVersion != 0 {
		if err := checkHistory(ctx, tx, keys, true); err != nil {
			return rec, err
		}
		ids := make([]string, len(keys))
		for i, k := range keys {
			ids[i] = k.RuleID
			if _, err := tx.Exec(ctx, `INSERT INTO promotion_ids (rule_id, limit_key, first_version) VALUES ($1, $2, $3) ON CONFLICT (rule_id) DO NOTHING`,
				k.RuleID, k.LimitKey, rec.RuleVersion); err != nil {
				return rec, wrap("activate: register "+k.RuleID, err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE promotion_ids SET retired_at = now(), retired_version = $2
			WHERE retired_at IS NULL AND NOT (rule_id = ANY($1))`, ids, rec.RuleVersion); err != nil {
			return rec, wrap("activate: retire", err)
		}
	}
	if cur.Epoch == 0 {
		_, err = tx.Exec(ctx, `INSERT INTO active_pointer (id, rule_version, catalog_version, epoch) VALUES (1, $1, $2, 1)`,
			next.RuleVersion, next.CatalogVersion)
	} else {
		_, err = tx.Exec(ctx, `UPDATE active_pointer SET rule_version = $1, catalog_version = $2, epoch = $3, updated_at = now() WHERE id = 1`,
			next.RuleVersion, next.CatalogVersion, next.Epoch)
	}
	if err != nil {
		return rec, wrap("activate: pointer", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE publish_requests SET state = 'active', outcome_rule_version = $2, outcome_catalog_version = $3,
		outcome_epoch = $4, updated_at = now() WHERE publish_id = $1`, publishID, next.RuleVersion, next.CatalogVersion, next.Epoch); err != nil {
		return rec, wrap("activate: outcome", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_log (actor, action, subject, checksum) VALUES ($1, 'publish', $2, $3)`,
		rec.RequestedBy, fmt.Sprintf("%s: rules %d, catalog %d, epoch %d", publishID, next.RuleVersion, next.CatalogVersion, next.Epoch), rec.Fingerprint); err != nil {
		return rec, wrap("activate: audit", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return rec, wrap("activate: commit", err)
	}
	rec.State, rec.Outcome = "active", next
	return rec, nil
}

// Revocations lists revoked rule IDs (sorted).
func (db *DB) Revocations(ctx context.Context) ([]string, error) {
	rows, err := db.Pool.Query(ctx, `SELECT rule_id FROM revocations ORDER BY rule_id`)
	if err != nil {
		return nil, wrap("revocations", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return ids, wrap("revocations", err)
}

// Revoke records an emergency revocation (version-independent).
func (db *DB) Revoke(ctx context.Context, ruleID, by, reason string, at time.Time) error {
	_, err := db.Pool.Exec(ctx, `INSERT INTO revocations (rule_id, revoked_at, revoked_by, reason) VALUES ($1, $2, $3, $4) ON CONFLICT (rule_id) DO NOTHING`,
		ruleID, at, by, reason)
	return wrap("revoke", err)
}
