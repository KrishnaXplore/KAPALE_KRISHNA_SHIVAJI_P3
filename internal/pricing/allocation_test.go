package pricing

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"p3/harness/generator"
	"p3/internal/rules"
)

var updateHashes = flag.Bool("update-hashes", false, "rewrite testdata/trace-hashes.json")

// moneyRule is one random order rule for the allocation properties.
func moneyRule(t *rapid.T, i int) string {
	id := fmt.Sprintf("o%d", i)
	stack := rapid.Bool().Draw(t, id+"-stackable")
	prio := rapid.IntRange(1, 9).Draw(t, id+"-priority")
	if rapid.Bool().Draw(t, id+"-percent") {
		bp := rapid.Int64Range(1, 10000).Draw(t, id+"-bp")
		return fmt.Sprintf(`{"id":%q,"pattern":[],"benefit":{"type":"order_percent_off","basis_points":%d},"policy":{"priority":%d,"stackable":%t}}`, id, bp, prio, stack)
	}
	amt := rapid.Int64Range(1, rules.MaxMoney).Draw(t, id+"-amount")
	return fmt.Sprintf(`{"id":%q,"pattern":[],"benefit":{"type":"order_amount_off","amount":%d},"policy":{"priority":%d,"stackable":%t}}`, id, amt, prio, stack)
}

// itemRule is one random stackable item rule on category x.
func itemRule(t *rapid.T, i int) string {
	id := fmt.Sprintf("i%d", i)
	bp := rapid.Int64Range(1, 10000).Draw(t, id+"-bp")
	return fmt.Sprintf(`{"id":%q,"pattern":[{"slot":"t","select":{"category":{"in":["x"]}},"qty":1,"role":"target"}],"benefit":{"type":"percent_off","slot":"t","basis_points":%d},"policy":{"priority":%d,"stackable":true,"repeat":{"max":%d}}}`,
		id, bp, 10+i, rapid.IntRange(1, 20).Draw(t, id+"-repeat"))
}

// compileRules is compile for a *rapid.T (not a testing.TB).
func compileRules(ruleJSON ...string) (*rules.Snapshot, error) {
	for i, r := range ruleJSON {
		ruleJSON[i] = `{"name":"test rule",` + r[1:]
	}
	return rules.Compile([]byte(`{"schema_version":1,"rules":[` + strings.Join(ruleJSON, ",") + `]}`))
}

// checkRefundProperties refunds a random split of the units in two parts
// and checks conservation, at-most-once and the error cases (M5).
func checkRefundProperties(t *rapid.T, res *Result) {
	refs := make([]UnitRef, len(res.Units))
	for i, u := range res.Units {
		refs[i] = UnitRef{u.Line, u.Pos}
	}
	perm := rapid.Permutation(refs).Draw(t, "refund order")
	k := rapid.IntRange(0, len(perm)).Draw(t, "first refund")
	j := rapid.IntRange(k, len(perm)).Draw(t, "second refund")
	a, err := Refund(res.Units, perm[:k])
	if err != nil {
		t.Fatal(err)
	}
	b, err := Refund(res.Units, perm[k:j])
	if err != nil {
		t.Fatal(err)
	}
	rest, _ := Refund(res.Units, perm[j:])
	if a+b+rest != res.Total {
		t.Fatalf("refunds %d + %d + kept %d ≠ total %d", a, b, rest, res.Total)
	}
	if err := CheckRefunds(res.Units, perm[:j]); err != nil {
		t.Fatal(err)
	}
	if j > 0 {
		twice := append(slices.Clone(perm[:j]), perm[0])
		if err := CheckRefunds(res.Units, twice); !errors.Is(err, ErrMoney) {
			t.Fatalf("unit refunded twice accepted: %v", err)
		}
	}
	if _, err := Refund(res.Units, []UnitRef{{Line: MaxLines, Pos: 0}}); !errors.Is(err, ErrUnknownUnit) {
		t.Fatalf("unknown unit: %v", err)
	}
}

// propCounts tallies, per property test, how many cases reached settlement
// and how many stopped on the search budget (reported by the test).
type propCounts struct{ settled, budget int }

func (c propCounts) report(t *testing.T) {
	t.Logf("cases reaching settlement: %d; search budget exhausted: %d", c.settled, c.budget)
	if c.settled == 0 {
		t.Fatal("no case reached settlement")
	}
}

// Random carts (zero and maximal prices included) under random item and
// order rules: M1–M5 hold on every settled result. Sizes are bounded so
// the cases are solvable; budget exhaustion is TestBudgetGuards' subject.
func TestMoneyProperties(t *testing.T) {
	var n propCounts
	rapid.Check(t, func(t *rapid.T) {
		var rs []string
		for i := range rapid.IntRange(0, 2).Draw(t, "item rules") {
			rs = append(rs, itemRule(t, i))
		}
		for i := range rapid.IntRange(1, 4).Draw(t, "order rules") {
			rs = append(rs, moneyRule(t, i))
		}
		price := rapid.OneOf(rapid.Int64Range(0, 3), rapid.Int64Range(0, 10_000), rapid.Int64Range(0, rules.MaxMoney))
		var lines []rules.Line
		for i := range rapid.IntRange(1, 6).Draw(t, "lines") {
			lines = append(lines, line(fmt.Sprintf("s%d", i), "x", price.Draw(t, fmt.Sprintf("price%d", i)), rapid.IntRange(1, 4).Draw(t, fmt.Sprintf("qty%d", i))))
		}
		snap, err := compileRules(rs...)
		if err != nil {
			t.Fatal(err)
		}
		res, err := Price(request(snap, lines...), Options{})
		if errors.Is(err, ErrSearchBudget) {
			n.budget++
			return // no winner, so no allocation to check
		}
		if err != nil {
			t.Fatal(err)
		}
		n.settled++
		if err := CheckMoney(res); err != nil {
			t.Fatal(err)
		}
		checkRefundProperties(t, res)
	})
	n.report(t)
}

// The oracle corpus generator (every rule type) under every search version.
func TestMoneyPropertiesSmall(t *testing.T) {
	var n propCounts
	rapid.Check(t, func(t *rapid.T) {
		c := generator.Small(rapid.Uint64().Draw(t, "seed"), generator.SmallLimits{MaxUnits: 10, MaxRules: 8})
		snap, err := rules.Compile(c.Rules)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			res, err := Price(Request{Rules: snap, Input: c.Input}, Options{SearchVersion: v})
			if errors.Is(err, ErrSearchBudget) {
				n.budget++
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			n.settled++
			if err := CheckMoney(res); err != nil {
				t.Fatalf("v%d: %v", v, err)
			}
			checkRefundProperties(t, res)
		}
	})
	n.report(t)
}

// CheckMoney catches each kind of broken allocation.
func TestCheckMoneyDetects(t *testing.T) {
	s := compile(t, `{"id":"ten","pattern":[],"benefit":{"type":"order_amount_off","amount":1000},"policy":{"priority":1}}`)
	good := mustPrice(t, request(s, line("a", "x", 1000, 3)), Options{})
	if err := CheckMoney(good); err != nil {
		t.Fatal(err)
	}
	for name, breakIt := range map[string]func(r *Result){
		"total":         func(r *Result) { r.Total++ },
		"paid":          func(r *Result) { r.Units[0].Paid++ },
		"negative paid": func(r *Result) { r.Units[0].OrderDiscount += 1000; r.Units[0].Paid -= 1000 },
		"rule sum":      func(r *Result) { r.Applied[0].Saving++ },
		"itemised":      func(r *Result) { r.Units[0].Discounts[0].Amount++ },
		"moved cent":    func(r *Result) { r.Units[0].Paid++; r.Units[1].Paid-- },
	} {
		r := *good
		r.Units = slices.Clone(good.Units)
		for i := range r.Units {
			r.Units[i].Discounts = slices.Clone(good.Units[i].Discounts)
		}
		r.Applied = slices.Clone(good.Applied)
		breakIt(&r)
		if err := CheckMoney(&r); !errors.Is(err, ErrMoney) {
			t.Errorf("%s: not detected (%v)", name, err)
		}
	}
}

// The published limits: 500 units at the maximum price, maximal amounts
// and 100% rules price without overflow and keep M1–M4.
func TestMoneyAtLimits(t *testing.T) {
	max := rules.MaxMoney
	// One rule of each money shape at its limit; few enough rules that the
	// search stays small, so the test is about money, not the budget.
	s := compile(t,
		fmt.Sprintf(`{"id":"bundle","pattern":[{"slot":"a","select":{"sku":{"in":["s0"]}},"qty":2,"role":"target"}],"benefit":{"type":"bundle_price","amount":%d},"policy":{"priority":9,"stackable":true,"repeat":{"max":50}}}`, max),
		`{"id":"all","pattern":[],"benefit":{"type":"order_percent_off","basis_points":9999},"policy":{"priority":2,"stackable":true}}`,
		fmt.Sprintf(`{"id":"amt","pattern":[],"benefit":{"type":"order_amount_off","amount":%d},"policy":{"priority":1,"stackable":true}}`, max))
	var lines []rules.Line
	for i := 0; i < 5; i++ { // 5 × 99 + 5 = 500 units, the cart limit
		lines = append(lines, line(fmt.Sprintf("s%d", i), "x", max, MaxQtyPerLine))
	}
	lines = append(lines, line("s5", "x", max, MaxUnits-5*MaxQtyPerLine))
	res, err := Price(request(s, lines...), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Gross != max*MaxUnits || res.OrderSavings == 0 || res.ItemSavings == 0 {
		t.Fatalf("gross %d", res.Gross)
	}
	if err := CheckMoney(res); err != nil {
		t.Fatal(err)
	}
	// Allocation itself at the limits: the largest total over the most units.
	w := make([]int64, MaxUnits)
	for i := range w {
		w[i] = max
	}
	var sum int64
	for _, v := range allocate(max*MaxUnits-1, w) {
		if v > max {
			t.Fatalf("share %d above weight", v)
		}
		sum += v
	}
	if sum != max*MaxUnits-1 {
		t.Fatalf("allocated %d", sum)
	}
}

func TestAllocateOverflowPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("mulDiv past int64 did not panic")
		}
	}()
	mulDiv(1<<62, 4, 1)
}

// traceRequest is TestDeterministic's cart: item, stackable and order rules.
func traceRequest(t testing.TB) Request {
	s := compile(t, ruleX, ruleY,
		`{"id":"DRINKS","pattern":[{"slot":"i","select":{"category":{"in":["drinks"]}},"qty":1,"role":"target","pick":"most_expensive"}],"benefit":{"type":"percent_off","slot":"i","basis_points":2500},"policy":{"priority":3,"stackable":true}}`,
		`{"id":"SPEND","pattern":[],"requires":{"items_subtotal":{"gte":5000}},"benefit":{"type":"order_amount_off","amount":500},"policy":{"priority":1,"stackable":true}}`,
		`{"id":"TENTH","pattern":[],"benefit":{"type":"order_percent_off","basis_points":1000},"policy":{"priority":2,"stackable":true}}`)
	return request(s, line("shirt", "shirts", 2000, 3), line("cap", "caps", 1000, 2), line("cola", "drinks", 300, 4), line("tea", "drinks", 250, 3))
}

var traceMeta = TraceMeta{RuleVersion: 12, CatalogVersion: 7, SemanticsVersion: 1}

func traceOf(t testing.TB, res *Result, m TraceMeta) ([]byte, string) {
	t.Helper()
	tr, err := res.AppendTrace(nil, m)
	if err != nil {
		t.Fatal(err)
	}
	h, err := res.TraceHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return tr, h
}

// 1,000 runs per search version and GOMAXPROCS setting give identical
// trace bytes and hashes, equal to the hashes stored by earlier processes
// (testdata/trace-hashes.json; a deliberate change: -update-hashes).
func TestTraceHashDeterministic(t *testing.T) {
	req := traceRequest(t)
	got := map[string]string{}
	for _, v := range versions {
		wantTr, want := traceOf(t, mustPrice(t, req, Options{SearchVersion: v}), traceMeta)
		for _, procs := range []int{1, runtime.NumCPU()} {
			prev := runtime.GOMAXPROCS(procs)
			for i := 0; i < 1000; i++ {
				tr, h := traceOf(t, mustPrice(t, req, Options{SearchVersion: v}), traceMeta)
				if h != want || string(tr) != string(wantTr) {
					runtime.GOMAXPROCS(prev)
					t.Fatalf("v%d GOMAXPROCS=%d run %d: %s, want %s", v, procs, i, h, want)
				}
			}
			runtime.GOMAXPROCS(prev)
		}
		got[fmt.Sprintf("v%d", v)] = want
	}
	path := filepath.Join("testdata", "trace-hashes.json")
	if *updateHashes {
		raw, _ := json.MarshalIndent(got, "", " ")
		if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for k, h := range got {
		if stored[k] != h {
			t.Errorf("%s trace hash %s, stored %s (a trace change must be deliberate: -update-hashes)", k, h, stored[k])
		}
	}
}

// The trace is valid JSON, names the versions and changes with them; the
// hash ignores Stats; an unknown semantics version has no encoding.
func TestTraceContents(t *testing.T) {
	res := mustPrice(t, traceRequest(t), Options{})
	tr, h := traceOf(t, res, traceMeta)
	if !json.Valid(tr) {
		t.Fatalf("not JSON: %s", tr)
	}
	var doc map[string]any
	json.Unmarshal(tr, &doc)
	for _, k := range []string{"rule_version", "catalog_version", "semantics_version", "search_version", "gross", "item_savings", "order_savings", "total", "applied", "units", "rejected"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("trace lacks %s", k)
		}
	}
	if !strings.HasPrefix(h, "sha256:") || len(h) != len("sha256:")+64 {
		t.Fatalf("hash %q", h)
	}
	for _, change := range []func(m *TraceMeta){
		func(m *TraceMeta) { m.RuleVersion++ },
		func(m *TraceMeta) { m.CatalogVersion++ },
	} {
		m := traceMeta
		change(&m)
		if _, h2 := traceOf(t, res, m); h2 == h {
			t.Error("a version is not in the hash")
		}
	}
	bad := traceMeta
	bad.SemanticsVersion = 2
	if _, err := res.TraceHash(bad); !errors.Is(err, ErrSemanticsVersion) {
		t.Errorf("semantics version 2: %v", err)
	}
	res.Stats.Nodes++
	if _, h2 := traceOf(t, res, traceMeta); h2 != h {
		t.Error("Stats changed the hash")
	}
	if got := string(appendJSONString(nil, "a\"b\\c\n")); got != `"a\"b\\c\u000a"` {
		t.Errorf("escape: %s", got)
	}
}

// Line totals come from the unit records and reconcile with the result.
func TestLineTotals(t *testing.T) {
	res := mustPrice(t, traceRequest(t), Options{})
	var paid, disc int64
	for i, l := range res.LineTotals() {
		if l.Line != i || l.Gross-l.Discount != l.Paid {
			t.Errorf("line %+v", l)
		}
		paid, disc = paid+l.Paid, disc+l.Discount
	}
	if paid != res.Total || disc != res.ItemSavings+res.OrderSavings {
		t.Errorf("lines paid %d discount %d, result %d %d", paid, disc, res.Total, res.ItemSavings+res.OrderSavings)
	}
}

// Oversized inputs are validation errors before any money arithmetic.
func TestMoneyValidation(t *testing.T) {
	s := compile(t, `{"id":"all","pattern":[],"benefit":{"type":"order_percent_off","basis_points":10000},"policy":{"priority":1}}`)
	for name, l := range map[string]rules.Line{
		"price above 10^10": line("a", "x", rules.MaxMoney+1, 1),
		"negative price":    line("a", "x", -1, 1),
	} {
		if _, err := Price(request(s, l), Options{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var lines []rules.Line
	for i := 0; i < 6; i++ {
		lines = append(lines, line(fmt.Sprintf("s%d", i), "x", 1, MaxQtyPerLine))
	}
	if _, err := Price(request(s, lines...), Options{}); !errors.Is(err, ErrCartTooLarge) {
		t.Errorf("594 units: %v", err)
	}
	for name, r := range map[string]string{
		"amount above 10^10": fmt.Sprintf(`{"id":"a","pattern":[],"benefit":{"type":"order_amount_off","amount":%d},"policy":{"priority":1}}`, rules.MaxMoney+1),
		"bp above 10000":     `{"id":"a","pattern":[],"benefit":{"type":"order_percent_off","basis_points":10001},"policy":{"priority":1}}`,
	} {
		if _, err := compileRules(r); err == nil {
			t.Errorf("%s compiled", name)
		}
	}
}

// M6: no floating-point type or float conversion in pricing code.
func TestNoFloats(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "float32" || x.Name == "float64" || x.Name == "complex64" || x.Name == "complex128" {
					t.Errorf("%s: %s", fset.Position(x.Pos()), x.Name)
				}
			case *ast.BasicLit:
				if x.Kind == token.FLOAT || x.Kind == token.IMAG {
					t.Errorf("%s: float literal %s", fset.Position(x.Pos()), x.Value)
				}
			}
			return true
		})
	}
}
