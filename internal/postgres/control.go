package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Draft is a stored control-plane draft.
type Draft struct {
	DraftID, Kind, Checksum, CreatedBy string
	Document                           []byte
	Editors                            []string // sorted
	UpdatedAt                          time.Time
}

// audit appends an audit row in tx.
func audit(ctx context.Context, tx pgx.Tx, actor, action, subject, checksum string) error {
	var sum any
	if checksum != "" {
		sum = checksum
	}
	_, err := tx.Exec(ctx, `INSERT INTO audit_log (actor, action, subject, checksum) VALUES ($1, $2, $3, $4)`, actor, action, subject, sum)
	return wrap("audit", err)
}

// SaveDraft creates (create = true) or replaces a draft's document, records
// the editor and appends the audit row, in one transaction. Replacing a
// draft of another kind or a missing draft is ErrNotFound.
func (db *DB) SaveDraft(ctx context.Context, create bool, d Draft, by string) error {
	return pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		if create {
			if _, err := tx.Exec(ctx, `INSERT INTO drafts (draft_id, kind, document, checksum, created_by) VALUES ($1, $2, $3, $4, $5)`,
				d.DraftID, d.Kind, d.Document, d.Checksum, by); err != nil {
				return wrap("draft insert", err)
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE drafts SET document = $3, checksum = $4, updated_at = now() WHERE draft_id = $1 AND kind = $2`,
				d.DraftID, d.Kind, d.Document, d.Checksum)
			if err != nil {
				return wrap("draft update", err)
			}
			if tag.RowsAffected() == 0 {
				return fmt.Errorf("%w: draft %s", ErrNotFound, d.DraftID)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO draft_editors (draft_id, editor) VALUES ($1, $2) ON CONFLICT DO NOTHING`, d.DraftID, by); err != nil {
			return wrap("draft editor", err)
		}
		action := "draft.update"
		if create {
			action = "draft.create"
		}
		return audit(ctx, tx, by, action, d.DraftID, d.Checksum)
	})
}

// GetDraft reads a draft with its editors.
func (db *DB) GetDraft(ctx context.Context, id string) (*Draft, error) {
	d := Draft{DraftID: id}
	err := db.Pool.QueryRow(ctx, `SELECT kind, document, checksum, created_by, updated_at,
		ARRAY(SELECT editor FROM draft_editors WHERE draft_id = $1 ORDER BY editor) FROM drafts WHERE draft_id = $1`, id).
		Scan(&d.Kind, &d.Document, &d.Checksum, &d.CreatedBy, &d.UpdatedAt, &d.Editors)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: draft %s", ErrNotFound, id)
	}
	return &d, wrap("draft", err)
}

// Simulation is a stored simulation summary.
type Simulation struct {
	DraftID, Checksum   string
	Carts, BudgetErrors int
	Result              []byte // JSON
}

// SaveSimulation stores a simulation and its audit row.
func (db *DB) SaveSimulation(ctx context.Context, s Simulation, by string) error {
	return pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO simulations (draft_id, checksum, carts, budget_errors, result, created_by) VALUES ($1, $2, $3, $4, $5, $6)`,
			s.DraftID, s.Checksum, s.Carts, s.BudgetErrors, string(s.Result), by); err != nil {
			return wrap("simulation", err)
		}
		return audit(ctx, tx, by, "draft.simulate", s.DraftID, s.Checksum)
	})
}

// LatestSimulation is the newest simulation of exactly this draft checksum
// (ErrNotFound if none).
func (db *DB) LatestSimulation(ctx context.Context, draftID, checksum string) (*Simulation, error) {
	s := Simulation{DraftID: draftID, Checksum: checksum}
	var res string
	err := db.Pool.QueryRow(ctx, `SELECT carts, budget_errors, result::text FROM simulations
		WHERE draft_id = $1 AND checksum = $2 ORDER BY simulation_id DESC LIMIT 1`, draftID, checksum).Scan(&s.Carts, &s.BudgetErrors, &res)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: simulation of %s at %s", ErrNotFound, draftID, checksum)
	}
	s.Result = []byte(res)
	return &s, wrap("simulation", err)
}

// HistoricalOrder is an order with its quote, for simulation.
type HistoricalOrder struct {
	OrderID    string
	Total      int64
	RedeemedAt time.Time
	Quote      *QuoteRow
}

// RecentOrders returns up to limit orders redeemed at or after since,
// newest first.
func (db *DB) RecentOrders(ctx context.Context, since time.Time, limit int) ([]HistoricalOrder, error) {
	rows, err := db.Pool.Query(ctx, `SELECT order_id, total, redeemed_at, quote_id FROM orders WHERE redeemed_at >= $1 ORDER BY redeemed_at DESC, order_id LIMIT $2`, since, limit)
	if err != nil {
		return nil, wrap("recent orders", err)
	}
	var out []HistoricalOrder
	var ids []string
	for rows.Next() {
		var o HistoricalOrder
		var qid string
		if err := rows.Scan(&o.OrderID, &o.Total, &o.RedeemedAt, &qid); err != nil {
			return nil, err
		}
		out = append(out, o)
		ids = append(ids, qid)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("recent orders", err)
	}
	byID := map[string]*QuoteRow{}
	qrows, err := db.Pool.Query(ctx, `SELECT `+quoteCols+` FROM quotes WHERE quote_id = ANY($1)`, ids)
	if err != nil {
		return nil, wrap("order quotes", err)
	}
	defer qrows.Close()
	for qrows.Next() {
		q, err := scanQuote(qrows)
		if err != nil {
			return nil, err
		}
		byID[q.QuoteID] = q
	}
	if err := qrows.Err(); err != nil {
		return nil, wrap("order quotes", err)
	}
	for i := range out {
		out[i].Quote = byID[ids[i]]
	}
	return out, nil
}

// Credential is a service credential.
type Credential struct {
	CredentialID, Kid, Service string
	SecretHash                 []byte // SHA-256 of the secret
	Scopes                     []string
	CreatedAt, ExpiresAt       time.Time
	RevokedAt                  *time.Time
}

// InsertCredential stores a credential and its audit row.
func (db *DB) InsertCredential(ctx context.Context, c Credential, by string) error {
	return pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO credentials (credential_id, kid, secret_hash, scopes, expires_at, service) VALUES ($1, $2, $3, $4, $5, $6)`,
			c.CredentialID, c.Kid, c.SecretHash, c.Scopes, c.ExpiresAt, c.Service); err != nil {
			return wrap("credential", err)
		}
		return audit(ctx, tx, by, "credential.issue", c.CredentialID+" service:"+c.Service, "")
	})
}

// RevokeCredential sets revoked_at (once) and appends the audit row.
func (db *DB) RevokeCredential(ctx context.Context, kid, by string) error {
	return pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		var id string
		var already bool
		err := tx.QueryRow(ctx, `SELECT credential_id, revoked_at IS NOT NULL FROM credentials WHERE kid = $1 FOR UPDATE`, kid).Scan(&id, &already)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: credential %s", ErrNotFound, kid)
		}
		if err != nil {
			return wrap("credential revoke", err)
		}
		if already { // a repeated revoke is a no-op: one audit row per revocation
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = now() WHERE credential_id = $1`, id); err != nil {
			return wrap("credential revoke", err)
		}
		return audit(ctx, tx, by, "credential.revoke", id, "")
	})
}

// CredentialByKid reads one credential (ErrNotFound if none).
func (db *DB) CredentialByKid(ctx context.Context, kid string) (*Credential, error) {
	rows, err := db.Pool.Query(ctx, credentialSQL+` WHERE kid = $1`, kid)
	if err != nil {
		return nil, wrap("credential", err)
	}
	cs, err := scanCredentials(rows)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, fmt.Errorf("%w: credential %s", ErrNotFound, kid)
	}
	return &cs[0], nil
}

// Credentials reads every credential (the gateway's cache).
func (db *DB) Credentials(ctx context.Context) ([]Credential, error) {
	rows, err := db.Pool.Query(ctx, credentialSQL+` ORDER BY kid`)
	if err != nil {
		return nil, wrap("credentials", err)
	}
	return scanCredentials(rows)
}

const credentialSQL = `SELECT credential_id, kid, service, secret_hash, scopes, created_at, expires_at, revoked_at FROM credentials`

func scanCredentials(rows pgx.Rows) ([]Credential, error) {
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		var c Credential
		if err := rows.Scan(&c.CredentialID, &c.Kid, &c.Service, &c.SecretHash, &c.Scopes, &c.CreatedAt, &c.ExpiresAt, &c.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, wrap("credentials", rows.Err())
}

// AuditEntry is one audit row.
type AuditEntry struct {
	ID                               int64
	At                               time.Time
	Actor, Action, Subject, Checksum string
}

// Audit lists audit rows with ID below before (0: newest), newest first.
func (db *DB) Audit(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	if before <= 0 {
		before = 1<<63 - 1
	}
	rows, err := db.Pool.Query(ctx, `SELECT audit_id, at, actor, action, subject, coalesce(checksum, '') FROM audit_log
		WHERE audit_id < $1 ORDER BY audit_id DESC LIMIT $2`, before, limit)
	if err != nil {
		return nil, wrap("audit", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var a AuditEntry
		if err := rows.Scan(&a.ID, &a.At, &a.Actor, &a.Action, &a.Subject, &a.Checksum); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, wrap("audit", rows.Err())
}

// VersionInfo is a stored rule or catalog version without its document.
type VersionInfo struct {
	Kind      string // rules | catalog
	Version   int64
	Checksum  string
	CreatedAt time.Time
}

// Versions lists every stored rule and catalog version, oldest first.
func (db *DB) Versions(ctx context.Context) ([]VersionInfo, error) {
	rows, err := db.Pool.Query(ctx, `SELECT 'rules', version_id, checksum, created_at FROM rule_versions
		UNION ALL SELECT 'catalog', catalog_version, checksum, created_at FROM catalog_versions ORDER BY 1 DESC, 2`)
	if err != nil {
		return nil, wrap("versions", err)
	}
	defer rows.Close()
	var out []VersionInfo
	for rows.Next() {
		var v VersionInfo
		if err := rows.Scan(&v.Kind, &v.Version, &v.Checksum, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, wrap("versions", rows.Err())
}
