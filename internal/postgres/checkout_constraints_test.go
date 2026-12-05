package postgres_test

import (
	"strings"
	"testing"

	"p3/internal/postgres/pgtest"
)

// Checkout tables (migration 0002): each statement must be rejected with
// the named constraint or trigger message.
func TestCheckoutConstraints(t *testing.T) {
	db := pgtest.Open(t)
	seed(t, db)
	for _, q := range []string{
		`INSERT INTO customers (customer_id) VALUES ('c1')`,
		`INSERT INTO orders (order_id, quote_id, customer_id, principal_id, total, redeemed_at) VALUES ('o1', 'q_01ARZ3NDEKTSV4RRFFQ69G5FAV', 'c1', 'p', 450, now())`,
		`INSERT INTO order_units VALUES ('o1', 0, 0, 450)`,
		`INSERT INTO redemption_events (order_id, customer_id, limit_key, rule_id, redeemed_at) VALUES ('o1', 'c1', 'A', 'A', now())`,
		`INSERT INTO customer_visits VALUES ('c1', '2027-04-01', 1)`,
		`INSERT INTO refunds (refund_id, order_id, principal_id, amount) VALUES ('r1', 'o1', 'p', 450)`,
		`INSERT INTO refund_units VALUES ('o1', 0, 0, 'r1', 450)`,
	} {
		if _, err := db.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	for _, c := range []struct{ name, sql, want string }{
		{"second order for a quote", `INSERT INTO orders (order_id, quote_id, customer_id, principal_id, total, redeemed_at) VALUES ('o2', 'q_01ARZ3NDEKTSV4RRFFQ69G5FAV', 'c1', 'p', 1, now())`, "orders_one_per_quote"},
		{"negative paid", `INSERT INTO order_units VALUES ('o1', 0, 1, -1)`, "order_units_paid_nonnegative"},
		{"negative visits", `INSERT INTO customer_visits VALUES ('c1', '2027-05-01', -1)`, "customer_visits_count_nonnegative"},
		{"unit refunded twice", `INSERT INTO refunds (refund_id, order_id, principal_id, amount) VALUES ('r2', 'o1', 'p', 450); INSERT INTO refund_units VALUES ('o1', 0, 0, 'r2', 450)`, "refund_units_once"},
		{"refund unit of another order", `INSERT INTO refund_units VALUES ('o9', 0, 0, 'r1', 1)`, "refund_units_order_id_line_unit_fkey"},
		{"second claim per key per order", `INSERT INTO redemption_events (order_id, customer_id, limit_key, rule_id, redeemed_at) VALUES ('o1', 'c1', 'A', 'B', now())`, "redemption_events_one_claim_per_key"},
		{"claim update", `UPDATE redemption_events SET redeemed_at = now()`, "redemption_events is immutable"},
		{"claim delete", `DELETE FROM redemption_events`, "redemption_events is immutable"},
		{"order update", `UPDATE orders SET total = 1`, "orders is immutable"},
		{"order unit update", `UPDATE order_units SET paid = 0`, "order_units is immutable"},
		{"refund delete", `DELETE FROM refund_units`, "refund_units is immutable"},
		{"empty principal", `INSERT INTO orders (order_id, quote_id, principal_id, total, redeemed_at) VALUES ('o3', 'q_01ARZ3NDEKTSV4RRFFQ69G5FAV', '', 1, now())`, "orders_principal_id_check"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := db.Pool.Exec(ctx, c.sql)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}
