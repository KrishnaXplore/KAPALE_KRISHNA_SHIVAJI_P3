package pricing

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/rules"
)

var noon = time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC)

var versions = []int{SearchV1PerUnit, SearchV2UnitClass, SearchV3Decompose}

func compile(t testing.TB, ruleJSON ...string) *rules.Snapshot {
	t.Helper()
	for i, r := range ruleJSON {
		if !strings.Contains(r, `"name"`) {
			ruleJSON[i] = `{"name":"test rule",` + r[1:]
		}
	}
	s, err := rules.Compile([]byte(`{"schema_version":1,"rules":[` + strings.Join(ruleJSON, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func item(sku, cat string, price int64) rules.Item {
	return rules.Item{SKU: sku, Category: cat, UnitPrice: price}
}

func line(sku, cat string, price int64, qty int) rules.Line {
	return rules.Line{Item: item(sku, cat, price), Qty: qty}
}

func request(s *rules.Snapshot, lines ...rules.Line) Request {
	return Request{Rules: s, Input: rules.EvalInput{At: noon, Location: time.UTC, Branch: "B1", Channel: "app", Lines: lines, Facts: &rules.CustomerFacts{}}}
}

func mustPrice(t testing.TB, req Request, opt Options) *Result {
	t.Helper()
	res, err := Price(req, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func applied(res *Result) string {
	var b strings.Builder
	for i, a := range res.Applied {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(a.RuleID)
		if a.Count > 1 {
			b.WriteString("x")
			b.WriteByte(byte('0' + a.Count))
		}
	}
	return b.String()
}

func reason(res *Result, id string) string {
	for _, r := range res.Rejected {
		if r.RuleID == id {
			return r.Reason
		}
	}
	return ""
}

const (
	ruleX = `{"id":"X","pattern":[{"slot":"buy","select":{"category":{"in":["shirts"]}},"qty":2,"role":"qualifier"},` +
		`{"slot":"get","select":{"sku":{"in":["cap"]}},"qty":1,"role":"target","pick":"cheapest"}],` +
		`"benefit":{"type":"percent_off","slot":"get","basis_points":10000},"policy":{"priority":10}}`
	ruleY = `{"id":"Y","pattern":[{"slot":"item","select":{"category":{"in":["shirts"]}},"qty":1,"role":"target"}],` +
		`"benefit":{"type":"percent_off","slot":"item","basis_points":4000},"policy":{"priority":5}}`
)

// ALGORITHM §7.1: exact search finds $34; greedy by priority stops at $40.
func TestGreedyTrap(t *testing.T) {
	s := compile(t, ruleX, ruleY)
	req := request(s, line("shirt", "shirts", 2000, 2), line("cap", "caps", 1000, 1))
	for _, v := range versions {
		res := mustPrice(t, req, Options{SearchVersion: v})
		if res.Total != 3400 || applied(res) != "Yx2" {
			t.Fatalf("v%d: total %d applied %q, want 3400 Yx2", v, res.Total, applied(res))
		}
		if res.Stats.GreedyTotal != 4000 {
			t.Errorf("v%d: greedy %d, want 4000", v, res.Stats.GreedyTotal)
		}
		if r := reason(res, "X"); r != ReasonWorseTotal {
			t.Errorf("v%d: X rejected %q, want worse_total", v, r)
		}
		g, err := Greedy(req, Options{SearchVersion: v})
		if err != nil || g.Total != 4000 || applied(g) != "X" {
			t.Errorf("v%d: Greedy() = %v %v", v, g, err)
		}
	}
}

// Phase 2 §4: on a $100 cart a $5 item discount keeps a $30 order offer
// (threshold $95) and totals $65; the $10 discount misses it ($90).
func TestThresholdAfterItemDiscounts(t *testing.T) {
	s := compile(t,
		`{"id":"OFF10","pattern":[{"slot":"i","select":{"sku":{"in":["a"]}},"qty":1,"role":"target"}],"benefit":{"type":"amount_off","slot":"i","amount":1000},"policy":{"priority":9}}`,
		`{"id":"OFF5","pattern":[{"slot":"i","select":{"sku":{"in":["a"]}},"qty":1,"role":"target"}],"benefit":{"type":"amount_off","slot":"i","amount":500},"policy":{"priority":8}}`,
		`{"id":"SPEND95","pattern":[],"requires":{"items_subtotal":{"gte":9500}},"benefit":{"type":"order_amount_off","amount":3000},"policy":{"priority":1}}`,
	)
	req := request(s, line("a", "x", 10000, 1))
	for _, v := range versions {
		res := mustPrice(t, req, Options{SearchVersion: v})
		if res.Total != 6500 || applied(res) != "OFF5 SPEND95" {
			t.Fatalf("v%d: total %d applied %q, want 6500 OFF5 SPEND95", v, res.Total, applied(res))
		}
		if res.ItemSubtotal != 9500 || res.OrderSavings != 3000 {
			t.Errorf("v%d: S %d order %d", v, res.ItemSubtotal, res.OrderSavings)
		}
		if r := reason(res, "OFF10"); r != ReasonWorseTotal {
			t.Errorf("v%d: OFF10 rejected %q, want worse_total", v, r)
		}
	}
}

func TestCartLimits(t *testing.T) {
	s := compile(t, ruleY)
	many := make([]rules.Line, MaxLines+1)
	for i := range many {
		many[i] = line("shirt", "shirts", 100, 1)
	}
	fiveHundredOne := make([]rules.Line, 6)
	for i := range fiveHundredOne {
		fiveHundredOne[i] = line("shirt", "shirts", 100, 99)
	}
	fiveHundredOne = append(fiveHundredOne[:5], line("shirt", "shirts", 100, 6)) // 501 units
	for _, tc := range []struct {
		name  string
		lines []rules.Line
		want  error
	}{
		{"101 lines", many, ErrCartTooLarge},
		{"qty 100", []rules.Line{line("shirt", "shirts", 100, 100)}, ErrCartTooLarge},
		{"501 units", fiveHundredOne, ErrCartTooLarge},
		{"qty 0", []rules.Line{line("shirt", "shirts", 100, 0)}, ErrInvalidInput},
		{"negative price", []rules.Line{line("shirt", "shirts", -1, 1)}, ErrInvalidInput},
	} {
		_, err := Price(request(s, tc.lines...), Options{})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err %v, want %v", tc.name, err, tc.want)
		}
	}
	// Exactly at the limits prices fine: 100 lines, 500 units.
	at := make([]rules.Line, MaxLines)
	for i := range at {
		at[i] = line("shirt", "shirts", 100, 5)
	}
	none := compile(t, `{"id":"NONE","pattern":[{"slot":"i","select":{"sku":{"in":["zzz"]}},"qty":1,"role":"target"}],"benefit":{"type":"percent_off","slot":"i","basis_points":1000},"policy":{"priority":0}}`)
	if _, err := Price(request(none, at...), Options{}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
}

// A cart whose units cross 64-unit word boundaries prices the same under
// both search versions, with every reward unit where §3 puts it: buy 2 get
// the cheapest free over 130 units, 43 applications, the 43 cheapest free.
func TestWordBoundary(t *testing.T) {
	s := compile(t, `{"id":"B2G1","pattern":[{"slot":"buy","select":{"category":{"in":["a"]}},"qty":2,"role":"qualifier"},`+
		`{"slot":"get","select":{"category":{"in":["a"]}},"qty":1,"role":"target","pick":"cheapest"}],`+
		`"benefit":{"type":"percent_off","slot":"get","basis_points":10000},"policy":{"priority":1}}`)
	req := request(s, line("x", "a", 300, 50), line("y", "a", 100, 40), line("z", "a", 200, 40))
	for _, v := range versions {
		res := mustPrice(t, req, Options{SearchVersion: v})
		// 130 units: 43 apps need 86 qualifiers + 43 free; free = the 40
		// units at 100 and 3 at 200.
		if want := int64(50*300 + 40*100 + 40*200 - 40*100 - 3*200); res.Total != want || res.Applied[0].Count != 43 {
			t.Fatalf("v%d: total %d count %d, want %d ×43", v, res.Total, res.Applied[0].Count, want)
		}
		free := res.Applied[0].Slots[1]
		for i, u := range free {
			want := 50 + i // the 100-priced line, units 50..89
			if i >= 40 {
				want = 90 + i - 40 // then the first three 200-priced units
			}
			if u != want {
				t.Fatalf("v%d: free unit %d is %d, want %d", v, i, u, want)
			}
		}
	}
}

// The work budget and the deadline are separate guards, each reported with
// the phase it stopped in; neither ever yields a worse price.
func TestBudgetGuards(t *testing.T) {
	s := compile(t, ruleX, ruleY)
	req := request(s, line("shirt", "shirts", 2000, 2), line("cap", "caps", 1000, 1))
	full := mustPrice(t, req, Options{})
	for _, tc := range []struct {
		name  string
		opt   Options
		stop  string
		phase string
	}{
		{"work during retrieval", Options{WorkBudget: 1}, "work", "prepare"},
		{"work during search", Options{WorkBudget: full.Stats.Work - 1}, "work", "search"},
		{"deadline", Options{Expired: func() bool { return true }}, "deadline", "prepare"},
	} {
		_, err := Price(req, tc.opt)
		var be *BudgetError
		if !errors.As(err, &be) || !errors.Is(err, ErrSearchBudget) || be.Stop != tc.stop || be.Phase != tc.phase {
			t.Errorf("%s: err %v, want %s during %s", tc.name, err, tc.stop, tc.phase)
		}
	}
	// The exact budget the search needs is enough, and gives the same result.
	if res, err := Price(req, Options{WorkBudget: full.Stats.Work}); err != nil || res.Total != full.Total {
		t.Fatalf("budget = work: %v %v", res, err)
	}
	// A deadline that never expires changes nothing.
	if res := mustPrice(t, req, Options{Expired: func() bool { return false }}); res.Total != full.Total || res.Stats.Work != full.Stats.Work {
		t.Fatalf("no-op deadline changed the result")
	}
}

// Same inputs and search settings: identical results, 1,000 times.
func TestDeterministic(t *testing.T) {
	s := compile(t, ruleX, ruleY,
		`{"id":"DRINKS","pattern":[{"slot":"i","select":{"category":{"in":["drinks"]}},"qty":1,"role":"target","pick":"most_expensive"}],"benefit":{"type":"percent_off","slot":"i","basis_points":2500},"policy":{"priority":3,"stackable":true}}`,
		`{"id":"SPEND","pattern":[],"requires":{"items_subtotal":{"gte":5000}},"benefit":{"type":"order_amount_off","amount":500},"policy":{"priority":1,"stackable":true}}`,
		`{"id":"TENTH","pattern":[],"benefit":{"type":"order_percent_off","basis_points":1000},"policy":{"priority":2,"stackable":true}}`)
	req := request(s, line("shirt", "shirts", 2000, 3), line("cap", "caps", 1000, 2), line("cola", "drinks", 300, 4), line("tea", "drinks", 250, 3))
	for _, v := range versions {
		first := mustPrice(t, req, Options{SearchVersion: v})
		for i := 0; i < 1000; i++ {
			if got := mustPrice(t, req, Options{SearchVersion: v}); !reflect.DeepEqual(got, first) {
				t.Fatalf("v%d run %d differs", v, i)
			}
		}
	}
}

// opt.decompose on realistic carts: the same 200 representative carts as
// BenchmarkPrice. Wherever the joint search (v2) proves a winner within the
// default budget, v3 returns the identical result (total, winner,
// assignment, settlement and reasons); v3 also proves every cart v2 does.
func TestDecomposeMatchesJoint(t *testing.T) {
	spec := generator.PricingRepresentative
	snap, err := rules.Compile(generator.PricingVersion(spec))
	if err != nil {
		t.Fatal(err)
	}
	compared, decomposed := 0, 0
	const carts = 200
	v3proved := 0
	for seed := uint64(0); seed < carts; seed++ {
		req := Request{Rules: snap, Input: generator.PricingInput(spec, seed)}
		split, err3 := Price(req, Options{SearchVersion: SearchV3Decompose})
		if err3 == nil {
			v3proved++
		}
		joint, err := Price(req, Options{SearchVersion: SearchV2UnitClass})
		if err != nil {
			continue
		}
		if err3 != nil {
			t.Fatalf("seed %d: v2 proved a winner, v3 failed: %v", seed, err3)
		}
		if split.Stats.Components > 0 {
			decomposed++
		}
		joint.Stats, split.Stats = Stats{}, Stats{}
		joint.SearchVersion = split.SearchVersion
		if !reflect.DeepEqual(joint, split) {
			t.Fatalf("seed %d: v3 differs from v2:\n v2 %+v\n v3 %+v", seed, joint, split)
		}
		compared++
	}
	if compared < carts/2 || decomposed < compared/2 {
		t.Fatalf("compared %d carts, decomposed %d", compared, decomposed)
	}
	t.Logf("%d carts: v2 proved %d, all compared identical to v3 (%d of them decomposed); v3 proved %d", carts, compared, decomposed, v3proved)
}

// New quotes run under v3 by default; an explicit version (replay) is
// honoured as recorded.
func TestDefaultSearchVersion(t *testing.T) {
	req := request(compile(t, ruleX, ruleY), line("shirt", "shirts", 2000, 2), line("cap", "caps", 1000, 1))
	if res := mustPrice(t, req, Options{}); res.SearchVersion != SearchV3Decompose {
		t.Fatalf("default ran v%d, want v3", res.SearchVersion)
	}
	if res := mustPrice(t, req, Options{SearchVersion: SearchV1PerUnit}); res.SearchVersion != SearchV1PerUnit {
		t.Fatalf("recorded v1 ran v%d", res.SearchVersion)
	}
}
