package checkout_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"p3/internal/checkout"
)

func TestRefund(t *testing.T) {
	e := newEnv(t)
	q := e.quote(e.instance, "c1", time.Time{}, "burger:2", "cola")
	o := e.redeem(e.instance, app, "r", q).Response.Order
	refund := func(key string, units ...[2]int) (*checkout.Result, error) {
		return e.co.Refund(ctx, app, key, checkout.RefundRequest{OrderID: o.OrderID, Units: units})
	}
	r, err := refund("f1", [2]int{0, 1}, [2]int{0, 0})
	if err != nil || r.Response.Status != 200 || r.Response.Refund.Amount != o.Units[0].Paid+o.Units[1].Paid {
		t.Fatalf("%v %+v", err, r)
	}
	// Retry: byte-identical; same units in another order is the same input.
	again, err := refund("f1", [2]int{0, 0}, [2]int{0, 1})
	if err != nil || !again.Replayed || string(again.Raw) != string(r.Raw) {
		t.Fatalf("retry: %v %+v", err, again)
	}
	// Overlap with a refunded unit: nothing refunded, the unit named.
	ov, err := refund("f2", [2]int{0, 0}, [2]int{1, 0})
	if err != nil || ov.Response.Code != "unit_already_refunded" || len(ov.Response.Units) != 1 || ov.Response.Units[0] != [2]int{0, 0} {
		t.Fatalf("overlap: %v %+v", err, ov)
	}
	if e.count(`SELECT count(*) FROM refund_units`) != 2 {
		t.Fatal("partial refund on overlap")
	}
	// Validation: unknown unit, duplicate unit, empty; wrong principal; missing order.
	for i, units := range [][][2]int{{{5, 0}}, {{1, 0}, {1, 0}}, {}} {
		if _, err := refund(fmt.Sprintf("bad-%d", i), units...); !errors.Is(err, checkout.ErrInvalidUnits) {
			t.Fatalf("bad %d: %v", i, err)
		}
	}
	if _, err := e.co.Refund(ctx, checkout.Principal{ID: "till-2", Scope: "app"}, "x", checkout.RefundRequest{OrderID: o.OrderID, Units: [][2]int{{1, 0}}}); !errors.Is(err, checkout.ErrForbidden) {
		t.Fatalf("principal: %v", err)
	}
	if _, err := e.co.Refund(ctx, app, "x", checkout.RefundRequest{OrderID: "o_missing", Units: [][2]int{{1, 0}}}); !errors.Is(err, checkout.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := refund("f1", [2]int{1, 0}); !errors.Is(err, checkout.ErrKeyReused) {
		t.Fatalf("reused key: %v", err)
	}
	// Total refunded never exceeds what was paid.
	if r, _ := refund("f3", [2]int{1, 0}); r.Response.Status != 200 {
		t.Fatalf("%+v", r.Response)
	}
	if e.count(`SELECT sum(amount) FROM refunds`) != int(o.Total) {
		t.Fatal("refunds do not sum to the order total")
	}
}

// Concurrent overlapping refunds: the order lock serialises them; every
// unit is refunded exactly once.
func TestConcurrentRefunds(t *testing.T) {
	e := newEnv(t)
	o := e.redeem(e.instance, app, "r", e.quote(e.instance, "c1", time.Time{}, "burger:3", "cola:3")).Response.Order
	b := e.newInstance(nil)
	sets := [][][2]int{{{0, 0}, {0, 1}}, {{0, 1}, {0, 2}}, {{0, 2}, {1, 0}}, {{1, 0}, {1, 1}}, {{1, 1}, {1, 2}}, {{1, 2}, {0, 0}}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i, s := range sets {
		wg.Add(1)
		go func(i int, s [][2]int) {
			defer wg.Done()
			in := e.instance
			if i%2 == 1 {
				in = b
			}
			r, err := in.co.Refund(ctx, app, fmt.Sprintf("c-%d", i), checkout.RefundRequest{OrderID: o.OrderID, Units: s})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Response.Status == 200 {
				ok++
			} else if r.Response.Code != "unit_already_refunded" {
				t.Errorf("%+v", r.Response)
			}
		}(i, s)
	}
	wg.Wait()
	if ok == 0 || e.count(`SELECT count(*) FROM refund_units`) != 2*ok {
		t.Fatalf("%d refunds", ok)
	}
	if e.count(`SELECT count(*) - count(DISTINCT (line, unit)) FROM refund_units`) != 0 {
		t.Fatal("a unit refunded twice")
	}
}
