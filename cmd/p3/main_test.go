package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"p3/internal/gateway"
	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/migrations"
)

// capture runs f with stdout redirected and returns what it printed.
func capture(t *testing.T, f func() error) string {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err := f()
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestCredentialsIssue: `p3 credentials issue` creates a working admin
// credential and one audit row by system:cli.
func TestCredentialsIssue(t *testing.T) {
	url := pgtest.Empty(t)
	ctx := context.Background()
	db, err := postgres.Open(ctx, url, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := postgres.Migrate(ctx, db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	tok := capture(t, func() error {
		return credentials([]string{"issue", "--database-url", url, "--service", "ops-admin", "--scope", "role:admin", "--expires", "24h"})
	})
	if !strings.HasPrefix(tok, "p3s_") {
		t.Fatalf("token %q", tok)
	}
	creds := &gateway.Credentials{DB: db}
	if err := creds.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := creds.Authenticate(tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Service != "ops-admin" || !strings.Contains(strings.Join(c.Scopes, " "), "role:admin") {
		t.Fatalf("credential %+v", c)
	}
	var n int
	db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE actor='system:cli' AND action='credential.issue'`).Scan(&n) //nolint:errcheck
	if n != 1 {
		t.Fatalf("audit rows: %d", n)
	}
	// Over 90 days is refused.
	if err := credentials([]string{"issue", "--database-url", url, "--service", "x", "--expires", "2200h"}); err == nil {
		t.Fatal("a 2200h credential was issued")
	}
}

// TestTokenTool: keygen + mint produce a token the gateway verifier accepts.
func TestTokenTool(t *testing.T) {
	dir := t.TempDir()
	if err := token([]string{"keygen", "--out", dir}); err != nil {
		t.Fatal(err)
	}
	tok := capture(t, func() error {
		return token([]string{"--kind", "sso", "--key", filepath.Join(dir, "dev1.key"), "--sub", "alice", "--roles", "marketing.editor,admin"})
	})
	v := &gateway.Verifier{Issuer: "p3-sso", Audience: "p3", Keys: &gateway.JWKS{Source: filepath.Join(dir, "jwks.json")}}
	c, err := v.Verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub != "alice" || len(c.Roles) != 2 {
		t.Fatalf("claims %+v", c)
	}
	cust := capture(t, func() error {
		return token([]string{"--kind", "customer", "--key", filepath.Join(dir, "dev1.key"), "--sub", "cust-9"})
	})
	cv := &gateway.Verifier{Issuer: "p3-customers", Audience: "p3", Keys: &gateway.JWKS{Source: filepath.Join(dir, "jwks.json")}}
	if _, err := cv.Verify(context.Background(), cust); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(context.Background(), cust); err == nil {
		t.Fatal("a customer token passed as SSO")
	}
}
