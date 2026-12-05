package postgres_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
)

func TestVisitRecentOrdersKeepsMembershipAcrossBatches(t *testing.T) {
	db := pgtest.Open(t)
	seed(t, db)
	template, err := db.Quote(ctx, "q_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	insert := func(i int) {
		t.Helper()
		q := *template
		q.QuoteID = fmt.Sprintf("q_%026d", i)
		q.RequestID = fmt.Sprintf("request-%d", i)
		if _, _, _, err := db.InsertQuote(ctx, &q); err != nil {
			t.Fatal(err)
		}
		_, err := db.Pool.Exec(ctx, `INSERT INTO orders (order_id, quote_id, principal_id, total, redeemed_at)
			VALUES ($1,$2,'till',$3,$4)`, fmt.Sprintf("order-%d", i), q.QuoteID, q.Total, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(2)
	insert(1)
	var seen []string
	err = db.VisitRecentOrders(ctx, at, 10, 1, func(batch []postgres.HistoricalOrder) error {
		if len(batch) != 1 || batch[0].Quote.Branch != template.Branch {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		if len(seen) == 0 {
			insert(3)
		}
		seen = append(seen, batch[0].OrderID)
		return nil
	})
	if err != nil || !slices.Equal(seen, []string{"order-1", "order-2"}) {
		t.Fatalf("visited %v, error %v", seen, err)
	}
}
