package pricing_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"p3/harness/oracle"
	"p3/internal/pricing"
	"p3/internal/rules"
)

// golden is one hand-derived cart (testdata/golden/*.json). Every rule type
// and every bug fix has one (AGENTS.md).
type golden struct {
	Why       string              `json:"why"`
	Rules     []map[string]any    `json:"rules"`
	Cart      [][]any             `json:"cart"` // [sku, category, price, qty, brand?, tags?]
	Total     int64               `json:"total"`
	Applied   string              `json:"applied"`
	Rejected  map[string]string   `json:"rejected"`
	Slots     map[string][][]int  `json:"slots"`
	Discounts []int64             `json:"discounts"`       // item discount per unit
	OrderDisc []int64             `json:"order_discounts"` // order discount per unit
	Paid      []int64             `json:"paid"`            // paid per unit
	Refund    *goldenRefund       `json:"refund"`          // units returned and the amount
	Greedy    int64               `json:"greedy"`
	Claims    map[string][]string `json:"claims"` // limit_key → committed claim times (RFC 3339)
}

type goldenRefund struct {
	Units  [][2]int `json:"units"` // [line, pos]
	Amount int64    `json:"amount"`
}

func loadGolden(t *testing.T, path string) (golden, pricing.Request) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	for _, r := range g.Rules {
		r["name"] = r["id"]
	}
	doc, _ := json.Marshal(map[string]any{"schema_version": 1, "rules": g.Rules})
	snap, err := rules.Compile(doc)
	if err != nil {
		t.Fatal(err)
	}
	var lines []rules.Line
	for _, c := range g.Cart {
		it := rules.Item{SKU: c[0].(string), Category: c[1].(string), UnitPrice: int64(c[2].(float64))}
		if len(c) > 4 {
			it.Brand = c[4].(string)
		}
		if len(c) > 5 {
			for _, tag := range c[5].([]any) {
				it.Tags = append(it.Tags, tag.(string))
			}
		}
		lines = append(lines, rules.Line{Item: it, Qty: int(c[3].(float64))})
	}
	facts := &rules.CustomerFacts{}
	for k, ts := range g.Claims {
		if facts.Redemptions == nil {
			facts.Redemptions = map[string][]time.Time{}
		}
		for _, s := range ts {
			at, err := time.Parse(time.RFC3339, s)
			if err != nil {
				t.Fatal(err)
			}
			facts.Redemptions[k] = append(facts.Redemptions[k], at)
		}
	}
	return g, pricing.Request{Rules: snap, Input: rules.EvalInput{
		At: time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC), Location: time.UTC,
		Branch: "B1", Channel: "app", Lines: lines, Facts: facts,
	}}
}

func appliedString(a []pricing.AppliedRule) string {
	var parts []string
	for _, r := range a {
		if r.Count > 1 {
			parts = append(parts, fmt.Sprintf("%s×%d", r.RuleID, r.Count))
		} else {
			parts = append(parts, r.RuleID)
		}
	}
	return strings.Join(parts, " ")
}

func oracleString(a []oracle.Applied) string {
	var parts []string
	for _, r := range a {
		if r.Count > 1 {
			parts = append(parts, fmt.Sprintf("%s×%d", r.RuleID, r.Count))
		} else {
			parts = append(parts, r.RuleID)
		}
	}
	return strings.Join(parts, " ")
}

func TestGoldenCarts(t *testing.T) {
	files, _ := filepath.Glob("testdata/golden/*.json")
	if len(files) < 20 {
		t.Fatalf("%d golden carts, want at least 20", len(files))
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			g, req := loadGolden(t, f)
			o, err := oracle.Solve(req.Rules, req.Input)
			if err != nil {
				t.Fatal(err)
			}
			if o.Total != g.Total || oracleString(o.Applied) != g.Applied {
				t.Fatalf("oracle disagrees with the hand derivation: %d %q, want %d %q", o.Total, oracleString(o.Applied), g.Total, g.Applied)
			}
			for _, v := range []int{pricing.SearchV1PerUnit, pricing.SearchV2UnitClass, pricing.SearchV3Decompose} {
				res, err := pricing.Price(req, pricing.Options{SearchVersion: v})
				if err != nil {
					t.Fatalf("v%d: %v", v, err)
				}
				if res.Total != g.Total || appliedString(res.Applied) != g.Applied {
					t.Fatalf("v%d: %d %q, want %d %q (%s)", v, res.Total, appliedString(res.Applied), g.Total, g.Applied, g.Why)
				}
				for id, want := range g.Rejected {
					got := ""
					for _, r := range res.Rejected {
						if r.RuleID == id {
							got = r.Reason
						}
					}
					if got != want {
						t.Errorf("v%d: %s rejected %q, want %q", v, id, got, want)
					}
				}
				for id, want := range g.Slots {
					for _, a := range res.Applied {
						if a.RuleID == id && !reflect.DeepEqual(a.Slots, want) {
							t.Errorf("v%d: %s slots %v, want %v", v, id, a.Slots, want)
						}
					}
				}
				if g.Discounts != nil {
					for u, want := range g.Discounts {
						if got := res.Units[u].ItemDiscount; got != want {
							t.Errorf("v%d: unit %d discount %d, want %d", v, u, got, want)
						}
					}
				}
				for u, want := range g.OrderDisc {
					if got := res.Units[u].OrderDiscount; got != want {
						t.Errorf("v%d: unit %d order discount %d, want %d", v, u, got, want)
					}
				}
				for u, want := range g.Paid {
					if got := res.Units[u].Paid; got != want {
						t.Errorf("v%d: unit %d paid %d, want %d", v, u, got, want)
					}
				}
				if g.Refund != nil {
					var refs []pricing.UnitRef
					for _, r := range g.Refund.Units {
						refs = append(refs, pricing.UnitRef{Line: r[0], Pos: r[1]})
					}
					if got, err := pricing.Refund(res.Units, refs); err != nil || got != g.Refund.Amount {
						t.Errorf("v%d: refund %d (%v), want %d", v, got, err, g.Refund.Amount)
					}
				}
				if g.Greedy != 0 && res.Stats.GreedyTotal != g.Greedy {
					t.Errorf("v%d: greedy %d, want %d", v, res.Stats.GreedyTotal, g.Greedy)
				}
				checkMoney(t, res)
			}
		})
	}
}

// checkMoney asserts the money invariants M1–M4 (ALGORITHM §5) with
// pricing.CheckMoney, plus a positive saving for every applied rule.
func checkMoney(t *testing.T, res *pricing.Result) {
	t.Helper()
	if err := pricing.CheckMoney(res); err != nil {
		t.Error(err)
	}
	var disc, sumApplied int64
	for _, u := range res.Units {
		if u.ItemDiscount < 0 || u.ItemDiscount > u.Price {
			t.Errorf("unit %d/%d discount %d outside [0, %d]", u.Line, u.Pos, u.ItemDiscount, u.Price)
		}
		disc += u.ItemDiscount
	}
	for _, a := range res.Applied {
		sumApplied += a.Saving
		if a.Saving <= 0 {
			t.Errorf("%s applied with saving %d", a.RuleID, a.Saving)
		}
	}
	if disc != res.ItemSavings || res.Gross-res.ItemSavings != res.ItemSubtotal ||
		res.ItemSubtotal-res.OrderSavings != res.Total || sumApplied != res.ItemSavings+res.OrderSavings {
		t.Errorf("money: gross %d item %d (units %d) S %d order %d total %d applied %d",
			res.Gross, res.ItemSavings, disc, res.ItemSubtotal, res.OrderSavings, res.Total, sumApplied)
	}
}
