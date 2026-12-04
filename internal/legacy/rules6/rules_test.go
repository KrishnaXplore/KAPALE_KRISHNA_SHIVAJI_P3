package rules6

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loadValid(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/valid_all_types.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseAllRuleTypes(t *testing.T) {
	got, err := Parse(loadValid(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	byID := map[string]Rule{}
	for _, r := range got {
		byID[r.ID] = r
	}
	if len(byID) != 7 {
		t.Fatalf("got %d rules, want 7", len(byID))
	}

	x := byID["X"]
	if x.Type != BuyXGetY || x.Buy != (Requirement{Selector{Category: "shirts"}, 2}) ||
		x.Get != (Requirement{Selector{SKU: "cap"}, 1}) || x.ExclusivityGroup != "apparel" {
		t.Errorf("X = %+v", x)
	}
	if !reflect.DeepEqual(x.Channels, []string{"app", "till"}) {
		t.Errorf("X channels = %v", x.Channels)
	}

	y := byID["Y"]
	if y.PercentBP != 4000 || y.Target != (Selector{Category: "shirts"}) || y.MinQty != 1 {
		t.Errorf("Y = %+v", y)
	}
	if !reflect.DeepEqual(y.Branches, []string{Wildcard}) || !reflect.DeepEqual(y.Channels, []string{Wildcard}) {
		t.Errorf("Y defaults: branches %v channels %v", y.Branches, y.Channels)
	}

	if c := byID["cap-200-off"]; c.Amount != 200 || !c.Stackable {
		t.Errorf("cap-200-off = %+v", c)
	}

	b := byID["meal-deal"]
	if b.BundlePrice != 899 || len(b.Components) != 3 || b.Components[1].Category != "drinks" {
		t.Errorf("meal-deal = %+v", b)
	}
	if !reflect.DeepEqual(b.Branches, []string{"B04", "B09"}) {
		t.Errorf("meal-deal branches = %v", b.Branches)
	}

	if s := byID["spend-50-save-5"]; s.MinSubtotal != 5000 || s.Benefit != (Benefit{Amount: 500}) {
		t.Errorf("spend-50-save-5 = %+v", s)
	}
	if n := byID["third-visit"]; n.N != 3 || n.Benefit != (Benefit{PercentBP: 1050}) {
		t.Errorf("third-visit = %+v", n)
	}
	if w := byID["welcome-15"]; w.LimitDays != 30 || w.LimitHours() != 720 {
		t.Errorf("welcome-15 limit = %d days, %d hours", w.LimitDays, w.LimitHours())
	}
}

// wrap puts one rule object into a rule-set document.
func wrap(rule string) []byte { return []byte(`{"rules":[` + rule + `]}`) }

func TestParseRejectsInvalidRules(t *testing.T) {
	cases := []struct {
		name, rule, wantField string
	}{
		{"missing id", `{"type":"percent_off","target":{"sku":"a"},"percent":10}`, "id"},
		{"bad id chars", `{"id":"a b","type":"percent_off","target":{"sku":"a"},"percent":10}`, "id"},
		{"unknown type", `{"id":"r","type":"bogo"}`, "type"},
		{"unknown field", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":10,"colour":"red"}`, "invalid rule"},
		{"percent zero", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":0}`, "percent"},
		{"percent over 100", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":100.01}`, "percent"},
		{"percent 3 decimals", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":12.555}`, "percent"},
		{"percent exponent", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":1e1}`, "percent"},
		{"percent negative", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":-5}`, "percent"},
		{"percent missing", `{"id":"r","type":"percent_off","target":{"sku":"a"}}`, "percent"},
		{"amount zero", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":0}`, "amount"},
		{"amount negative", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":-1}`, "amount"},
		{"amount fractional", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1.5}`, "invalid rule"},
		{"target missing", `{"id":"r","type":"amount_off","amount":100}`, "target"},
		{"target both", `{"id":"r","type":"amount_off","target":{"sku":"a","category":"b"},"amount":100}`, "target"},
		{"target empty", `{"id":"r","type":"amount_off","target":{"sku":""},"amount":100}`, "target"},
		{"target with qty", `{"id":"r","type":"amount_off","target":{"sku":"a","qty":2},"amount":100}`, "target.qty"},
		{"min_qty zero", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":100,"min_qty":0}`, "min_qty"},
		{"bxgy get missing", `{"id":"r","type":"bxgy","buy":{"category":"s","qty":2}}`, "get"},
		{"bxgy qty missing", `{"id":"r","type":"bxgy","buy":{"category":"s"},"get":{"sku":"c","qty":1}}`, "buy.qty"},
		{"bxgy qty zero", `{"id":"r","type":"bxgy","buy":{"category":"s","qty":0},"get":{"sku":"c","qty":1}}`, "buy.qty"},
		{"bundle no components", `{"id":"r","type":"bundle","components":[],"price":100}`, "components"},
		{"bundle price missing", `{"id":"r","type":"bundle","components":[{"sku":"a","qty":1}]}`, "price"},
		{"bundle price negative", `{"id":"r","type":"bundle","components":[{"sku":"a","qty":1}],"price":-1}`, "price"},
		{"threshold no benefit", `{"id":"r","type":"order_threshold","min_subtotal":100}`, "percent"},
		{"threshold both benefits", `{"id":"r","type":"order_threshold","min_subtotal":100,"percent":5,"amount":100}`, "percent"},
		{"threshold min missing", `{"id":"r","type":"order_threshold","amount":100}`, "min_subtotal"},
		{"nth n zero", `{"id":"r","type":"nth_visit","n":0,"percent":10}`, "n"},
		{"field of other type", `{"id":"r","type":"percent_off","target":{"sku":"a"},"percent":10,"price":5}`, "price"},
		{"window reversed", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"window":{"from":"2026-09-01T00:00:00Z","to":"2026-08-01T00:00:00Z"}}`, "window"},
		{"window equal", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"window":{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T00:00:00Z"}}`, "window"},
		{"window bad date", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"window":{"from":"2026-09-01"}}`, "window.from"},
		{"branches empty", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"branches":[]}`, "branches"},
		{"channel blank", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"channels":[" "]}`, "channels[0]"},
		{"limit zero", `{"id":"r","type":"amount_off","target":{"sku":"a"},"amount":1,"limit":{"per_customer_days":0}}`, "limit.per_customer_days"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(wrap(tc.rule))
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want *ValidationError, got %v", err)
			}
			for _, fe := range ve.Errors {
				if fe.Field == tc.wantField || strings.Contains(fe.Msg, tc.wantField) {
					return
				}
			}
			t.Fatalf("no error for %q in:\n%v", tc.wantField, err)
		})
	}
}

func TestParseReportsEveryError(t *testing.T) {
	doc := []byte(`{"rules":[
		{"id":"a","type":"percent_off","target":{"sku":"x"},"percent":0,"min_qty":0},
		{"id":"ok","type":"amount_off","target":{"sku":"x"},"amount":10},
		{"id":"c","type":"bundle","components":[],"price":-5}
	]}`)
	_, err := Parse(doc)
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %v", err)
	}
	if len(ve.Errors) != 4 {
		t.Fatalf("want 4 errors (percent, min_qty, components, price), got %d:\n%v", len(ve.Errors), err)
	}
	if ve.Errors[0].Index != 0 || ve.Errors[3].Index != 2 || ve.Errors[3].RuleID != "c" {
		t.Errorf("errors not attributed to the right rules:\n%v", err)
	}
	if !strings.Contains(err.Error(), `rules[2] (id="c"): price`) {
		t.Errorf("message lacks location: %v", err)
	}
}

func TestParseRejectsDuplicateIDs(t *testing.T) {
	_, err := Parse([]byte(`{"rules":[
		{"id":"dup","type":"amount_off","target":{"sku":"x"},"amount":10},
		{"id":"dup","type":"amount_off","target":{"sku":"y"},"amount":20}
	]}`))
	if err == nil || !strings.Contains(err.Error(), "duplicate of rules[0]") {
		t.Fatalf("want duplicate error, got %v", err)
	}
}

func TestParseRejectsBadDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"not json":          `{"rules":[`,
		"no rules":          `{"rules":[]}`,
		"rules absent":      `{}`,
		"unknown top field": `{"rules":[{"id":"a","type":"amount_off","target":{"sku":"x"},"amount":1}],"version":3}`,
		"trailing data":     `{"rules":[{"id":"a","type":"amount_off","target":{"sku":"x"},"amount":1}]} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc)); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestPercentToBP(t *testing.T) {
	for in, want := range map[string]int64{"40": 4000, "12.5": 1250, "12.55": 1255, "0.01": 1, "100": 10000, "100.00": 10000} {
		if got, err := percentToBP(in); err != nil || got != want {
			t.Errorf("percentToBP(%s) = %d, %v; want %d", in, got, err, want)
		}
	}
}

func compileValid(t *testing.T) *RuleSet {
	t.Helper()
	rs, err := CompileJSON(12, loadValid(t))
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func ids(rs []*Rule) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.ID
	}
	return out
}

func TestCompileTieOrder(t *testing.T) {
	rs := compileValid(t)
	// priority desc (X=10, Y=5, rest 0), then id asc
	want := []string{"X", "Y", "cap-200-off", "meal-deal", "spend-50-save-5", "third-visit", "welcome-15"}
	if got := ids(rs.Rules()); !reflect.DeepEqual(got, want) {
		t.Fatalf("tie order = %v, want %v", got, want)
	}
	if rs.Version != 12 || rs.Checksum != Checksum(loadValid(t)) || len(rs.Checksum) != 64 {
		t.Errorf("version/checksum = %d %q", rs.Version, rs.Checksum)
	}
}

func TestCandidates(t *testing.T) {
	rs := compileValid(t)
	cases := []struct {
		name  string
		items []Item
		want  []string
	}{
		{
			// the brief's greedy trap: X matches by buy category and get sku, listed once
			name:  "shirts and cap",
			items: []Item{{"shirt-blue", "shirts"}, {"shirt-red", "shirts"}, {"cap", "hats"}},
			want:  []string{"X", "Y", "cap-200-off", "spend-50-save-5", "third-visit", "welcome-15"},
		},
		{
			name:  "bundle component by sku and by category",
			items: []Item{{"fries", "sides"}, {"cola", "drinks"}},
			want:  []string{"meal-deal", "spend-50-save-5", "third-visit"},
		},
		{
			name:  "unrelated item gets only cart-wide rules",
			items: []Item{{"salad", "greens"}},
			want:  []string{"spend-50-save-5", "third-visit"},
		},
		{
			name:  "empty cart",
			items: nil,
			want:  []string{"spend-50-save-5", "third-visit"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ids(rs.Candidates(tc.items)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("candidates = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCompileCopiesInput(t *testing.T) {
	in, err := Parse(loadValid(t))
	if err != nil {
		t.Fatal(err)
	}
	rs := Compile(1, "c", in)
	in[0].ID = "mutated"
	if _, ok := rs.ByID("mutated"); ok {
		t.Fatal("compiled set shares memory with its input")
	}
	if r, ok := rs.ByID("X"); !ok || r.ID != "X" {
		t.Fatal("ByID(X) lost")
	}
}

func TestWindowIsHalfOpen(t *testing.T) {
	from := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	w := Window{From: from, To: to}
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{from.Add(-time.Nanosecond), false},
		{from, true},
		{to.Add(-time.Nanosecond), true},
		{to, false},
	} {
		if got := w.Contains(tc.at); got != tc.want {
			t.Errorf("Contains(%v) = %v, want %v", tc.at, got, tc.want)
		}
	}
	if !(Window{}).Contains(from) {
		t.Error("open window should contain everything")
	}
}

func TestAvailableAt(t *testing.T) {
	rs := compileValid(t)
	meal, _ := rs.ByID("meal-deal")
	welcome, _ := rs.ByID("welcome-15")
	for _, tc := range []struct {
		r               *Rule
		branch, channel string
		want            bool
	}{
		{meal, "B04", "till", true},
		{meal, "B12", "till", false},
		{welcome, "B12", "app", true},
		{welcome, "B12", "till", false},
	} {
		if got := tc.r.AvailableAt(tc.branch, tc.channel); got != tc.want {
			t.Errorf("%s.AvailableAt(%s,%s) = %v, want %v", tc.r.ID, tc.branch, tc.channel, got, tc.want)
		}
	}
}
