package rules

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func checksum(t *testing.T, doc string) string {
	t.Helper()
	return mustCompile(t, doc).Checksum()
}

func TestCanonicalEquivalentInputs(t *testing.T) {
	for _, tc := range []struct{ name, a, b string }{
		{"key order and whitespace",
			`{"schema_version":1,"rules":[{"id":"R1","name":"rule","pattern":[{"slot":"item","select":{"category":{"in":["shirts"]}},"qty":1,"role":"target"}],"benefit":{"type":"percent_off","slot":"item","basis_points":4000},"policy":{"priority":1}}]}`,
			"{ \"rules\" : [ { \"policy\":{\"priority\":1}, \"benefit\":{\"basis_points\":4000,\"slot\":\"item\",\"type\":\"percent_off\"},\n \"pattern\":[{\"role\":\"target\",\"qty\":1,\"select\":{\"category\":{\"in\":[\"shirts\"]}},\"slot\":\"item\"}], \"name\":\"rule\", \"id\":\"R1\" } ], \"schema_version\" : 1 }"},
		{"explicit defaults",
			setJSON(ruleJSON()),
			setJSON(ruleJSON("enabled", "true", "limit_key", `"R1"`,
				"availability", `{"branches":["*"],"channels":["*"]}`,
				"pattern", `[{"slot":"item","select":{"category":{"in":["shirts"]}},"qty":1,"role":"target","pick":"any"}]`,
				"policy", `{"priority":1,"stackable":false,"standalone":false}`))},
		{"order benefit repeat default",
			setJSON(ruleJSON("pattern", "", "benefit", `{"type":"order_amount_off","amount":100}`)),
			setJSON(ruleJSON("pattern", "[]", "benefit", `{"type":"order_amount_off","amount":100}`, "policy", `{"priority":1,"repeat":{"max":1}}`))},
		{"equivalent comparisons",
			setJSON(eligRule(`{"customer.visits_this_month":{"eq":2}}`)),
			setJSON(eligRule(`{"customer.visits_this_month":{"gt":1,"lt":3}}`))},
		{"set order and duplicates",
			setJSON(selRule(`{"sku":{"in":["b","a","b"]}}`)),
			setJSON(selRule(`{"sku":{"in":["a","b"]}}`))},
		{"rule order",
			setJSON(ruleJSON("id", `"A"`), ruleJSON("id", `"B"`)),
			setJSON(ruleJSON("id", `"B"`), ruleJSON("id", `"A"`))},
		{"boolean operand order",
			setJSON(selRule(`{"any":[{"sku":{"in":["a"]}},{"all":[{"category":{"in":["c"]}},{"not":{"brand":{"in":["x"]}}}]}]}`)),
			setJSON(selRule(`{"any":[{"all":[{"not":{"brand":{"in":["x"]}}},{"category":{"in":["c"]}}]},{"sku":{"in":["a"]}}]}`))},
		{"NFC name", // the one designated NFC field
			setJSON(ruleJSON("name", `"Café deal"`)),
			setJSON(ruleJSON("name", `"Café deal"`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if a, b := checksum(t, tc.a), checksum(t, tc.b); a != b {
				t.Fatalf("checksums differ:\n%s\n%s", a, b)
			}
		})
	}
}

func TestCanonicalDistinctInputs(t *testing.T) {
	for _, tc := range []struct{ name, a, b string }{
		{"pattern order is meaningful",
			setJSON(ruleJSON("pattern", `[{"slot":"a","select":{"sku":{"in":["a"]}},"qty":1,"role":"target"},{"slot":"item","select":{"sku":{"in":["b"]}},"qty":1,"role":"target"}]`)),
			setJSON(ruleJSON("pattern", `[{"slot":"item","select":{"sku":{"in":["b"]}},"qty":1,"role":"target"},{"slot":"a","select":{"sku":{"in":["a"]}},"qty":1,"role":"target"}]`))},
		{"matched values are byte-exact", // NFC and NFD SKUs are different SKUs
			setJSON(selRule(`{"sku":{"in":["café"]}}`)),
			setJSON(selRule(`{"sku":{"in":["café"]}}`))},
		{"near the safe boundary",
			setJSON(eligRule(`{"cart.gross_subtotal":{"gte":9007199254740990}}`)),
			setJSON(eligRule(`{"cart.gross_subtotal":{"gte":9007199254740991}}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if a, b := checksum(t, tc.a), checksum(t, tc.b); a == b {
				t.Fatalf("checksums equal: %s", a)
			}
		})
	}
	s := mustCompile(t, setJSON(eligRule(`{"cart.gross_subtotal":{"gte":9007199254740991}}`)))
	if !bytes.Contains(s.Canonical(), []byte(`"gte":9007199254740991`)) {
		t.Fatalf("boundary integer not exact: %s", s.Canonical())
	}
	// One past the boundary is rejected before any canonical bytes exist.
	_, err := Compile([]byte(setJSON(eligRule(`{"cart.gross_subtotal":{"gte":9007199254740992}}`))))
	var ve *ValidationError
	if !errors.As(err, &ve) || !strings.Contains(ve.Errors[0].Reason, "safe range") {
		t.Fatalf("got %v", err)
	}
}

// A matched value is never normalised: an NFD rule does not match an NFC item.
func TestMatchedValuesNotNormalised(t *testing.T) {
	s := mustCompile(t, setJSON(selRule(`{"sku":{"in":["café"]}}`)))
	nfc, nfd := Item{SKU: "café"}, Item{SKU: "café"}
	if s.SlotMatches(0, 0, &nfc) || !s.SlotMatches(0, 0, &nfd) {
		t.Fatal("SKU matching must be byte-exact")
	}
	if !strings.Contains(s.Rule(0).Name, "rule") || !bytes.Contains(s.Canonical(), []byte("café")) {
		t.Fatalf("canonical changed the SKU: %s", s.Canonical())
	}
}

// Reordering all/any operands changes neither matches nor rejection reasons.
func TestOperandOrderKeepsBehaviour(t *testing.T) {
	selA := `{"any":[{"sku":{"in":["a"]}},{"all":[{"category":{"in":["c"]}},{"not":{"unit_price":{"gte":500}}}]},{"tags":{"all":["t1","t2"]}}]}`
	selB := `{"any":[{"tags":{"all":["t2","t1"]}},{"all":[{"not":{"unit_price":{"gte":500}}},{"category":{"in":["c"]}}]},{"sku":{"in":["a"]}}]}`
	condA := `{"any":[{"all":[{"branch":{"in":["B1"]}},{"day_of_week":{"in":["wed"]}}]},{"customer.visits_this_month":{"gte":3}}]}`
	condB := `{"any":[{"customer.visits_this_month":{"gte":3}},{"all":[{"day_of_week":{"in":["wed"]}},{"branch":{"in":["B1"]}}]}]}`
	sa := mustCompile(t, setJSON(ruleJSON("eligibility", condA, "pattern", `[{"slot":"item","select":`+selA+`,"qty":1,"role":"target"}]`)))
	sb := mustCompile(t, setJSON(ruleJSON("eligibility", condB, "pattern", `[{"slot":"item","select":`+selB+`,"qty":1,"role":"target"}]`)))
	if sa.Checksum() != sb.Checksum() {
		t.Fatal("checksums differ")
	}
	items := []Item{
		{SKU: "a"}, {SKU: "b", Category: "c", UnitPrice: 499}, {SKU: "b", Category: "c", UnitPrice: 500},
		{SKU: "z", Tags: []string{"t1"}}, {SKU: "z", Tags: []string{"t2", "t1"}},
	}
	for i := range items {
		if sa.SlotMatches(0, 0, &items[i]) != sb.SlotMatches(0, 0, &items[i]) {
			t.Fatalf("item %d matches differently", i)
		}
	}
	for _, in := range []EvalInput{
		{At: noon, Location: time.UTC, Branch: "B1", Facts: &CustomerFacts{}},
		{At: noon, Location: time.UTC, Branch: "B2", Facts: &CustomerFacts{VisitsThisMonth: 3}},
		{At: noon, Location: time.UTC, Branch: "B2", Facts: &CustomerFacts{}},
		{At: noon, Location: time.UTC, Branch: "B1"},
	} {
		if a, b := sa.Eligible(0, evalCtx(t, in)), sb.Eligible(0, evalCtx(t, in)); a != b {
			t.Fatalf("reasons differ: %q vs %q", a, b)
		}
	}
}

// The canonical bytes are RFC 8785: object keys sorted by UTF-16 code units,
// RFC 8785 string escapes, and they compile back to identical bytes.
func TestCanonicalFormProperties(t *testing.T) {
	docs := []string{setJSON(ruleJSON("name", `"quote \" backslash \\ ctl \u0001 tab \t snow ☃ slash /"`))}
	for _, f := range []string{"examples/aptos-templates.json", "examples/beyond-templates.json"} {
		b, err := os.ReadFile(filepath.Join(schemaDir, f))
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, string(b))
	}
	b, err := os.ReadFile("testdata/spend-x-get-gift.json")
	if err != nil {
		t.Fatal(err)
	}
	docs = append(docs, string(b))
	for _, doc := range docs {
		s := mustCompile(t, doc)
		c := s.Canonical()
		root, err := parseJSON(c)
		if err != nil {
			t.Fatalf("canonical bytes do not parse: %v", err)
		}
		checkSortedKeys(t, root)
		again := mustCompile(t, string(c))
		if !bytes.Equal(again.Canonical(), c) || again.Checksum() != s.Checksum() {
			t.Fatal("canonical round trip changed the bytes")
		}
	}
	c := mustCompile(t, docs[0]).Canonical()
	if want := `"quote \" backslash \\ ctl \u0001 tab \t snow ☃ slash /"`; !bytes.Contains(c, []byte(want)) {
		t.Fatalf("escapes: %s", c)
	}
}

func checkSortedKeys(t *testing.T, n *node) {
	t.Helper()
	switch n.kind {
	case kObject:
		for i := 1; i < len(n.obj); i++ {
			if utf16Less(n.obj[i].key, n.obj[i-1].key) || n.obj[i].key == n.obj[i-1].key {
				t.Fatalf("keys out of order: %q before %q", n.obj[i-1].key, n.obj[i].key)
			}
		}
		for _, m := range n.obj {
			checkSortedKeys(t, m.val)
		}
	case kArray:
		for _, v := range n.arr {
			checkSortedKeys(t, v)
		}
	}
}

func utf16Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// The snapshot owns its data: changing the input, the returned canonical
// copy or a returned candidate list changes nothing.
func TestSnapshotImmutable(t *testing.T) {
	doc := []byte(setJSON(ruleJSON("id", `"A"`), ruleJSON("id", `"B"`, "pattern", `[{"slot":"item","select":{"sku":{"in":["cap"]}},"qty":1,"role":"target"}]`)))
	s, err := Compile(doc)
	if err != nil {
		t.Fatal(err)
	}
	sum, canon := s.Checksum(), s.Canonical()
	shirt := []Line{line(item("tee", "shirts", 1000), 1)}
	before := append([]int(nil), s.Candidates(shirt, nil)...)
	for i := range doc {
		doc[i] = 'x'
	}
	c := s.Canonical()
	for i := range c {
		c[i] = 0
	}
	cands := s.Candidates(shirt, nil)
	for i := range cands {
		cands[i] = 1
	}
	if s.Checksum() != sum || !bytes.Equal(s.Canonical(), canon) {
		t.Fatal("snapshot changed")
	}
	if after := s.Candidates(shirt, nil); len(after) != len(before) || after[0] != before[0] {
		t.Fatalf("lookups changed: %v vs %v", after, before)
	}
	if mustCompile(t, string(canon)).Checksum() != sum {
		t.Fatal("canonical bytes no longer compile to the same checksum")
	}
}
