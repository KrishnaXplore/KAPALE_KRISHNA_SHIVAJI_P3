package postgres_test

import (
	"strings"
	"testing"

	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
)

const sum = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// seed stores rule version 1, catalog version 1 (one item "a" at B1), the
// active pointer at epoch 1, a promotion ID and one open quote.
func seed(t *testing.T, db *postgres.DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO rule_versions (checksum, schema_version, canonical) VALUES ('` + sum + `', 1, '\x7b7d')`,
		`INSERT INTO catalog_versions (checksum, schema_version, timezone, canonical) VALUES ('` + sum + `', 1, 'UTC', '\x7b7d')`,
		`INSERT INTO catalog_items (catalog_version, sku, category, brand) VALUES (1, 'a', 'food', 'x')`,
		`INSERT INTO catalog_prices (catalog_version, branch_id, sku, unit_price) VALUES (1, 'B1', 'a', 500)`,
		`INSERT INTO active_pointer (id, rule_version, catalog_version, epoch) VALUES (1, 1, 1, 1)`,
		`INSERT INTO promotion_ids (rule_id, limit_key, first_version) VALUES ('A', 'A', 1)`,
		`INSERT INTO quotes (quote_id, caller_scope, request_id, request_fingerprint, rule_version, catalog_version,
			semantics_version, search_version, work_budget, branch, channel, evaluated_at, timezone,
			business_weekday, business_minute, business_date, business_month, lines, facts_available,
			redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash)
		 VALUES ('q_01ARZ3NDEKTSV4RRFFQ69G5FAV', 'svc', 'r1', '` + sum + `', 1, 1, 1, 3, 200000, 'B1', 'app',
			'2027-04-14 12:30Z', 'UTC', 3, 750, '2027-04-14', '2027-04-01', '[{}]', false,
			'2027-04-14 12:45Z', 500, 50, 0, 450, '[]', '\x00', '` + sum + `')`,
	} {
		if _, err := db.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
}

// Each statement must be rejected, with the named constraint or trigger
// message in the error.
func TestConstraints(t *testing.T) {
	db := pgtest.Open(t)
	seed(t, db)
	cases := []struct{ name, sql, want string }{
		// Immutable versions.
		{"rule version update", `UPDATE rule_versions SET canonical = '\x00'`, "rule_versions is immutable"},
		{"rule version delete", `DELETE FROM rule_versions`, "rule_versions is immutable"},
		{"catalog version update", `UPDATE catalog_versions SET timezone = 'Europe/Paris'`, "catalog_versions is immutable"},
		{"catalog item update", `UPDATE catalog_items SET brand = 'y'`, "catalog_items is immutable"},
		{"catalog price update", `UPDATE catalog_prices SET unit_price = 1`, "catalog_prices is immutable"},
		{"price above max", `INSERT INTO catalog_prices VALUES (1, 'B2', 'a', 10000000001)`, "catalog_prices_unit_price_range"},
		{"negative price", `INSERT INTO catalog_prices VALUES (1, 'B2', 'a', -1)`, "catalog_prices_unit_price_range"},
		{"price for unknown item", `INSERT INTO catalog_prices VALUES (1, 'B2', 'zzz', 1)`, "catalog_prices_catalog_version_sku_fkey"},
		{"bad checksum", `INSERT INTO rule_versions (checksum, schema_version, canonical) VALUES ('md5:x', 1, '\x00')`, "rule_versions_checksum_check"},
		// Active pointer.
		{"second pointer row", `INSERT INTO active_pointer VALUES (2, 1, 1, 1)`, "active_pointer_single_row"},
		{"epoch skips", `UPDATE active_pointer SET epoch = 3`, "epoch must increase by one"},
		{"epoch repeats", `UPDATE active_pointer SET rule_version = 1`, "epoch must increase by one"},
		{"pointer delete", `DELETE FROM active_pointer`, "active_pointer cannot be deleted"},
		{"pointer to missing version", `UPDATE active_pointer SET rule_version = 99, epoch = 2`, "active_pointer_rule_version_fkey"},
		// Promotion IDs.
		{"limit_key change", `UPDATE promotion_ids SET limit_key = 'other'`, "limit_key of A cannot change"},
		{"promotion id delete", `DELETE FROM promotion_ids`, "promotion_ids cannot be deleted"},
		{"retired pair", `UPDATE promotion_ids SET retired_at = now()`, "promotion_ids_retired_pair"},
		// Quotes.
		{"duplicate request", `INSERT INTO quotes SELECT * FROM quotes`, "quotes_pkey"},
		{"same scope and request id", `INSERT INTO quotes SELECT 'q_01ARZ3NDEKTSV4RRFFQ69G5FAW', caller_scope, request_id, request_fingerprint, rule_version, catalog_version, semantics_version, search_version, work_budget, status, branch, channel, customer_id, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month, lines, facts_available, facts, facts_revision, revoked, redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash, created_at FROM quotes`, "quotes_request_unique"},
		{"quote total changes", `UPDATE quotes SET status = 'redeemed', total = 1, gross = 51`, "quotes snapshot is immutable"},
		{"quote delete", `DELETE FROM quotes`, "quotes cannot be deleted"},
		{"quote reopen", `UPDATE quotes SET status = 'open'`, "status open -> open not allowed"},
		{"totals don't reconcile", `INSERT INTO quotes SELECT 'q_01ARZ3NDEKTSV4RRFFQ69G5FAW', caller_scope, 'r2', request_fingerprint, rule_version, catalog_version, semantics_version, search_version, work_budget, status, branch, channel, customer_id, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month, lines, facts_available, facts, facts_revision, revoked, redeem_by, gross, item_discount, order_discount, total + 1, allocations, trace, trace_hash, created_at FROM quotes`, "quotes_totals_reconcile"},
		{"redeem with new id", `UPDATE quotes SET status = 'redeemed', quote_id = 'q_01ARZ3NDEKTSV4RRFFQ69G5FAW'`, "quotes snapshot is immutable"},
		{"bad quote id", `INSERT INTO quotes SELECT 'x', caller_scope, 'r3', request_fingerprint, rule_version, catalog_version, semantics_version, search_version, work_budget, status, branch, channel, customer_id, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month, lines, facts_available, facts, facts_revision, revoked, redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash, created_at FROM quotes`, "quotes_id_format"},
		// Publish requests.
		{"publish changes nothing", `INSERT INTO publish_requests (publish_id, requested_by, payload_fingerprint, expected_epoch) VALUES ('p', 'ops', '` + sum + `', 0)`, "publish_requests_changes_something"},
		// Credentials and append-only logs.
		{"credential > 90 days", `INSERT INTO credentials (credential_id, kid, service, secret_hash, scopes, created_at, expires_at) VALUES ('c', 'k', 'svc', '\x` + strings.Repeat("00", 32) + `', '{quote}', '2027-01-01Z', '2027-04-02Z')`, "credentials_max_lifetime"},
		{"audit update", `INSERT INTO audit_log (actor, action, subject) VALUES ('a', 'b', 'c'); UPDATE audit_log SET actor = 'z'`, "audit_log is immutable"},
		// Visits and refunds.
		{"negative visits", `INSERT INTO customers VALUES ('cu1', 0); INSERT INTO customer_visits VALUES ('cu1', '2027-04-01', -1)`, "customer_visits_count_nonnegative"},
		{"visit month not first", `INSERT INTO customers VALUES ('cu2', 0); INSERT INTO customer_visits VALUES ('cu2', '2027-04-02', 1)`, "customer_visits_business_month_check"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx, err := db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, c.sql)
			if err == nil {
				t.Fatalf("accepted: %s", c.sql)
			}
			if !strings.Contains(err.Error(), c.want) && !strings.Contains(postgres.ConstraintName(err), c.want) {
				t.Fatalf("rejected for another reason: %v (want %q)", err, c.want)
			}
		})
	}
}

// Allowed changes still work: the one-step epoch, retiring once, redeeming.
func TestAllowedTransitions(t *testing.T) {
	db := pgtest.Open(t)
	seed(t, db)
	for _, q := range []string{
		`UPDATE active_pointer SET epoch = 2`,
		`UPDATE promotion_ids SET retired_at = now(), retired_version = 1`,
		`UPDATE quotes SET status = 'redeemed'`,
	} {
		if _, err := db.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`UPDATE promotion_ids SET retired_at = NULL, retired_version = NULL`, // no un-retire
		`UPDATE quotes SET status = 'open'`,                                  // no un-redeem
	} {
		if _, err := db.Pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
}
