package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
)

// migrateLockKey is the session-level advisory lock held by a migrator for
// its whole run, so two processes starting together cannot migrate at once.
const migrateLockKey int64 = 0x70335f6d69677274 // "p3_migrt"

// ErrMigrationChanged reports an applied migration whose file changed.
var ErrMigrationChanged = errors.New("postgres: applied migration changed")

// Migrate applies the *.sql files of files in name order. Each migration and
// its schema_migrations record commit in one transaction, so a failed
// migration leaves no partial change and no record. An applied migration
// is skipped when its checksum matches and is an error when it does not. It
// returns the names applied by this call.
func Migrate(ctx context.Context, db *DB, files fs.FS) ([]string, error) {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)

	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, wrap("migrate: acquire", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return nil, wrap("migrate: lock", err)
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrateLockKey) //nolint:errcheck // released with the session anyway

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name       text PRIMARY KEY,
		checksum   text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, wrap("migrate: schema_migrations", err)
	}
	applied := map[string]string{}
	rows, err := conn.Query(ctx, `SELECT name, checksum FROM schema_migrations`)
	if err != nil {
		return nil, wrap("migrate: read applied", err)
	}
	for rows.Next() {
		var n, c string
		if err := rows.Scan(&n, &c); err != nil {
			return nil, wrap("migrate: read applied", err)
		}
		applied[n] = c
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("migrate: read applied", err)
	}

	var done []string
	for _, name := range names {
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return done, err
		}
		sum := sha256.Sum256(body)
		checksum := "sha256:" + hex.EncodeToString(sum[:])
		if prev, ok := applied[name]; ok {
			if prev != checksum {
				return done, fmt.Errorf("%w: %s (applied %s, file %s)", ErrMigrationChanged, name, prev, checksum)
			}
			continue
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return done, wrap("migrate: begin "+name, err)
		}
		// No arguments: the simple protocol, so a file may hold many statements.
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			tx.Rollback(ctx) //nolint:errcheck // the Exec error is the one to report
			return done, wrap("migrate: "+name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name, checksum) VALUES ($1, $2)`, name, checksum); err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return done, wrap("migrate: record "+name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return done, wrap("migrate: commit "+name, err)
		}
		done = append(done, name)
	}
	return done, nil
}
