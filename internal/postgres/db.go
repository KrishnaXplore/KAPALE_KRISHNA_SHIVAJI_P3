// Package postgres holds every query and transaction of the service, so the
// concurrency SQL stays visible in one place (no ORM): migrations, rule and
// catalog versions, publishing, quotes. PostgreSQL 16, READ COMMITTED,
// pgx/v5.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB is a connection pool with the session settings of docs/database.md §2.
type DB struct{ Pool *pgxpool.Pool }

// Session settings (docs/database.md §2): a timeout returns retry_later
// with nothing committed.
var sessionSettings = map[string]string{
	"lock_timeout":                        "2s",
	"statement_timeout":                   "5s",
	"idle_in_transaction_session_timeout": "10s",
	"TimeZone":                            "UTC",
}

// Open connects a pool to url (a libpq URL or DSN). maxConns <= 0 keeps the
// pgxpool default.
func Open(ctx context.Context, url string, maxConns int32) (*DB, error) {
	return OpenWith(ctx, url, maxConns, nil)
}

// OpenWith is Open with session settings overridden (tests use it to make
// timeouts fire on purpose).
func OpenWith(ctx context.Context, url string, maxConns int32, settings map[string]string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	for k, v := range sessionSettings {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	for k, v := range settings {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{Pool: pool}, nil
}

// Close closes the pool.
func (db *DB) Close() { db.Pool.Close() }

// ConstraintName is the name of the constraint a PostgreSQL error violated,
// or the "p3: …" trigger message for trigger rejections; "" otherwise.
func ConstraintName(err error) string {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return ""
	}
	if pe.ConstraintName != "" {
		return pe.ConstraintName
	}
	return pe.Message
}

// IsUniqueViolation reports a unique or primary key violation.
func IsUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("postgres: %s: %w", op, err)
}
