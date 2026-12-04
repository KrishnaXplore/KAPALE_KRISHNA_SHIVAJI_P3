// Package pgtest gives tests a fresh, migrated PostgreSQL database.
//
// P3_TEST_DATABASE_URL names a server (any database on it; the user needs
// CREATEDB). Each call creates a database p3t_<random>, migrates it and
// drops it when the test ends. Without the variable the test is skipped,
// unless P3_REQUIRE_DB=1 (set by scripts/verify.sh), when it fails: a
// verification run never passes by skipping database tests.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"p3/internal/postgres"
	"p3/migrations"
)

// URL returns the server URL, skipping or failing the test without one.
func URL(t testing.TB) string {
	t.Helper()
	u := os.Getenv("P3_TEST_DATABASE_URL")
	if u == "" {
		if os.Getenv("P3_REQUIRE_DB") == "1" {
			t.Fatal("P3_TEST_DATABASE_URL is not set and P3_REQUIRE_DB=1: database tests cannot run")
		}
		t.Skip("P3_TEST_DATABASE_URL not set")
	}
	return u
}

// Empty creates an empty database and returns its URL (dropped at cleanup).
func Empty(t testing.TB) string {
	t.Helper()
	admin := URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("pgtest: connect: %v", err)
	}
	defer conn.Close(ctx)
	var b [6]byte
	rand.Read(b[:]) //nolint:errcheck // crypto/rand never fails on supported platforms
	name := "p3t_" + hex.EncodeToString(b[:])
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, admin)
		if err != nil {
			t.Logf("pgtest: drop %s: %v", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("pgtest: drop %s: %v", name, err)
		}
	})
	return withDatabase(t, admin, name)
}

// withDatabase is url with its database replaced (URL or keyword/value form).
func withDatabase(t testing.TB, raw, name string) string {
	if strings.HasPrefix(raw, "postgres://") || strings.HasPrefix(raw, "postgresql://") {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("pgtest: %v", err)
		}
		u.Path = "/" + name
		return u.String()
	}
	return raw + " dbname=" + name
}

// Open returns a pool on a fresh database with every migration applied.
func Open(t testing.TB) *postgres.DB {
	t.Helper()
	db := OpenEmpty(t)
	if _, err := postgres.Migrate(context.Background(), db, migrations.FS); err != nil {
		t.Fatalf("pgtest: migrate: %v", err)
	}
	return db
}

// OpenEmpty returns a pool on a fresh database without migrations.
func OpenEmpty(t testing.TB) *postgres.DB {
	t.Helper()
	db, err := postgres.Open(context.Background(), Empty(t), 0)
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}
