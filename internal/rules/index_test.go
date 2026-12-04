package rules

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// ---- independent oracle --------------------------------------------------------

// treeMatch evaluates the decoded selector tree directly: no plan, no index.
func treeMatch(s *Selector, it *Item) bool {
	has := func(l []string, v string) bool { return slices.Contains(l, v) }
	switch s.Op {
	case SelAll:
		for _, k := range s.Kids {
			if !treeMatch(k, it) {
				return false
			}
		}
		return true
	case SelAny:
		for _, k := range s.Kids {
			if treeMatch(k, it) {
				return true
			}
		}
		return false
	case SelNot:
		return !treeMatch(s.Kids[0], it)
	case SelSKU:
		return has(s.Strs, it.SKU)
	case SelCategory:
		return has(s.Strs, it.Category)
	case SelBrand:
		return has(s.Strs, it.Brand)
	case SelTagsAny:
		for _, t := range it.Tags {
			if has(s.Strs, t) {
				return true
			}
		}
		return false
	case SelTagsAll:
		for _, w := range s.Strs {
			if !has(it.Tags, w) {
				return false
			}
		}
		return true
	case SelUnitPrice:
		return it.UnitPrice >= s.Price.Lo && it.UnitPrice <= s.Price.Hi
	case SelAttribute:
		for _, a := range it.Attrs {
			if a.Name == s.Name && has(s.Strs, a.Value) {
				return true
			}
		}
		return false
	}
	panic("unknown selector")
}

// fullScan returns the rules that could legally apply: every slot has at
// least one cart line whose item matches it.
func fullScan(s *Snapshot, lines []Line) []int {
	var out []int
	for i := 0; i < s.Len(); i++ {
		ok := true
		for _, slot := range s.Rule(i).Pattern {
			found := false
			for li := range lines {
				if treeMatch(slot.Selector, &lines[li].Item) {
					found = true
					break
				}
			}
			ok = ok && found
		}
		if ok {
			out = append(out, i)
		}
	}
	return out
}

// ---- generators ------------------------------------------------------------

var (
	genSKUs  = []string{"s0", "s1", "s2", "s3", "s4"}
	genCats  = []string{"c0", "c1", "c2"}
	genTags  = []string{"t0", "t1", "t2"}
	genSizes = []string{"S", "M", "L"}
	prices   = []int64{50, 100, 300, 500, 900}
)

func pick(t *rapid.T, l []string, label string) []string {
	n := rapid.IntRange(1, 2).Draw(t, label+"n")
	out := make([]string, n)
	for i := range out {
		out[i] = rapid.SampledFrom(l).Draw(t, label)
	}
	return out
}

func quoteAll(l []string) string {
	q := make([]string, len(l))
	for i, s := range l {
		q[i] = `"` + s + `"`
	}
	return "[" + strings.Join(q, ",") + "]"
}

// genSel draws a selector of depth <= 4 with fan-out <= 2 (within limits).
func genSel(t *rapid.T, depth int) string {
	hi := 7 // 0-5 leaves, 6 not, 7 all/any
	if depth >= 4 {
		hi = 5 // leaves only
	}
	switch rapid.IntRange(0, hi).Draw(t, "op") {
	case 0:
		return `{"sku":{"in":` + quoteAll(pick(t, genSKUs, "sku")) + `}}`
	case 1:
		return `{"category":{"in":` + quoteAll(pick(t, genCats, "cat")) + `}}`
	case 2:
		return `{"brand":{"in":["b0"]}}`
	case 3:
		return `{"tags":{"` + rapid.SampledFrom([]string{"any", "all"}).Draw(t, "mode") + `":` + quoteAll(pick(t, genTags, "tag")) + `}}`
	case 4:
		return `{"attribute":{"name":"size","in":` + quoteAll(pick(t, genSizes, "size")) + `}}`
	case 5:
		return fmt.Sprintf(`{"unit_price":{"gte":%d,"lte":%d}}`, rapid.SampledFrom(prices[:3]).Draw(t, "lo"), rapid.SampledFrom(prices[2:]).Draw(t, "hi"))
	case 6:
		return `{"not":` + genSel(t, depth+1) + `}`
	default:
		op := rapid.SampledFrom([]string{"all", "any"}).Draw(t, "bool")
		return `{"` + op + `":[` + genSel(t, depth+1) + `,` + genSel(t, depth+1) + `]}`
	}
}

func genRuleSet(t *rapid.T) string {
	n := rapid.IntRange(1, 30).Draw(t, "rules")
	rules := make([]string, n)
	for i := range rules {
		slots := rapid.IntRange(0, 3).Draw(t, "slots")
		id := fmt.Sprintf(`"R%d"`, i)
		prio := fmt.Sprintf(`{"priority":%d}`, rapid.IntRange(-3, 3).Draw(t, "prio"))
		if slots == 0 {
			rules[i] = ruleJSON("id", id, "pattern", "", "benefit", `{"type":"order_amount_off","amount":100}`, "policy", prio)
			continue
		}
		var parts []string
		for j := 0; j < slots; j++ {
			role := "qualifier"
			if j == 0 {
				role = "target"
			}
			parts = append(parts, fmt.Sprintf(`{"slot":"s%d","select":%s,"qty":1,"role":"%s"}`, j, genSel(t, 1), role))
		}
		rules[i] = ruleJSON("id", id, "pattern", "["+strings.Join(parts, ",")+"]",
			"benefit", `{"type":"percent_off","slot":"s0","basis_points":1000}`, "policy", prio)
	}
	return setJSON(rules...)
}

func genRapidCart(t *rapid.T) []Line {
	n := rapid.IntRange(0, 6).Draw(t, "lines")
	lines := make([]Line, n)
	for i := range lines {
		it := Item{
			SKU:       rapid.SampledFrom(append(genSKUs, "zz")).Draw(t, "isku"),
			Category:  rapid.SampledFrom(append(genCats, "")).Draw(t, "icat"),
			Brand:     rapid.SampledFrom([]string{"", "b0", "b1"}).Draw(t, "ibrand"),
			UnitPrice: rapid.SampledFrom(prices).Draw(t, "iprice"),
		}
		for _, tag := range genTags {
			if rapid.Bool().Draw(t, "has"+tag) {
				it.Tags = append(it.Tags, tag)
			}
		}
		if rapid.Bool().Draw(t, "hasSize") {
			it.Attrs = []Attr{{"size", rapid.SampledFrom(genSizes).Draw(t, "isize")}}
		}
		lines[i] = Line{Item: it, Qty: 1}
	}
	return lines
}

// Indexed lookup returns every rule a full scan finds, in tie order; and
// the compiled matcher agrees with the tree evaluator.
func TestIndexRetainsFullScan(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s, err := Compile([]byte(genRuleSet(t)))
		if err != nil {
			t.Fatalf("generated rule set invalid: %v", err)
		}
		lines := genRapidCart(t)
		got := s.Candidates(lines, s.NewScratch())
		if !slices.IsSorted(got) {
			t.Fatalf("candidates not in tie order: %v", got)
		}
		for _, i := range fullScan(s, lines) {
			if _, found := slices.BinarySearch(got, i); !found {
				t.Fatalf("rule %s could apply but was not retrieved (candidates %v)", s.Rule(i).ID, got)
			}
		}
		for i := 0; i < s.Len(); i++ {
			for j, slot := range s.Rule(i).Pattern {
				for li := range lines {
					if s.SlotMatches(i, j, &lines[li].Item) != treeMatch(slot.Selector, &lines[li].Item) {
						t.Fatalf("plan and tree disagree: rule %s slot %d line %d", s.Rule(i).ID, j, li)
					}
				}
			}
		}
	})
}

func TestIndexPlacement(t *testing.T) {
	s := mustCompile(t, setJSON(
		// sku == "shirt" OR price < 1000: the price branch has no key -> fallback.
		selRuleID("SHIRT-OR-CHEAP", `{"any":[{"sku":{"in":["shirt"]}},{"unit_price":{"lt":1000}}]}`),
		selRuleID("NOT-SHIRT", `{"not":{"sku":{"in":["shirt"]}}}`),
		selRuleID("SHIRT-NOT-X", `{"all":[{"sku":{"in":["shirt"]}},{"not":{"brand":{"in":["x"]}}}]}`),
		selRuleID("SHIRT-OR-CAP", `{"any":[{"sku":{"in":["shirt"]}},{"category":{"in":["caps"]}}]}`),
		selRuleID("TAGGED", `{"tags":{"all":["vegan","hot"]}}`),
		ruleJSON("id", `"TWO-SLOT"`, "pattern", `[{"slot":"item","select":{"unit_price":{"gte":1}},"qty":1,"role":"target"},{"slot":"b","select":{"sku":{"in":["mug"]}},"qty":1,"role":"qualifier"}]`),
		ruleJSON("id", `"ORDER"`, "pattern", "", "benefit", `{"type":"order_percent_off","basis_points":500}`),
	))
	if s.FallbackRules() != 2 || s.CartWideRules() != 1 {
		t.Fatalf("fallback %d cart-wide %d", s.FallbackRules(), s.CartWideRules())
	}
	for _, tc := range []struct {
		name  string
		lines []Line
		want  []string
	}{
		{"cheap non-shirt", []Line{line(item("sock", "socks", 500), 1)}, []string{"NOT-SHIRT", "ORDER", "SHIRT-OR-CHEAP"}},
		{"shirt", []Line{line(item("shirt", "tops", 2000), 1)}, []string{"NOT-SHIRT", "ORDER", "SHIRT-NOT-X", "SHIRT-OR-CAP", "SHIRT-OR-CHEAP"}},
		{"cap category", []Line{line(item("c1", "caps", 2000), 1)}, []string{"NOT-SHIRT", "ORDER", "SHIRT-OR-CAP", "SHIRT-OR-CHEAP"}},
		{"mug keys the two-slot rule", []Line{line(item("mug", "kitchen", 2000), 1)}, []string{"NOT-SHIRT", "ORDER", "SHIRT-OR-CHEAP", "TWO-SLOT"}},
		{"tags all keyed by one tag", []Line{line(Item{SKU: "x", Tags: []string{"hot"}}, 1)}, []string{"NOT-SHIRT", "ORDER", "SHIRT-OR-CHEAP", "TAGGED"}},
		{"empty cart", nil, []string{"NOT-SHIRT", "ORDER", "SHIRT-OR-CHEAP"}},
	} {
		got := candidateIDs(s, tc.lines...)
		slices.Sort(got) // all priority 1, so tie order is id order already
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func selRuleID(id, sel string) string {
	return ruleJSON("id", `"`+id+`"`, "pattern", `[{"slot":"item","select":`+sel+`,"qty":1,"role":"target"}]`)
}
