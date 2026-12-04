package rules

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const schemaDir = "../../docs/schema"

func mustCompileFile(t *testing.T, path string) *Snapshot {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Compile(b)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return s
}

func item(sku, category string, price int64) Item {
	return Item{SKU: sku, Category: category, UnitPrice: price}
}

func line(it Item, qty int) Line { return Line{Item: it, Qty: qty} }

func candidateIDs(s *Snapshot, lines ...Line) []string {
	var ids []string
	for _, i := range s.Candidates(lines, nil) {
		ids = append(ids, s.Rule(i).ID)
	}
	return ids
}

// The Phase 0 examples (six Aptos templates, rolling 30-day limit, tiers,
// weekday combo) and the Phase 1 examples compile, with the expected
// stages, slots, references and candidates.
func TestExamplesCompile(t *testing.T) {
	aptos := mustCompileFile(t, filepath.Join(schemaDir, "examples/aptos-templates.json"))
	beyond := mustCompileFile(t, filepath.Join(schemaDir, "examples/beyond-templates.json"))
	extra := mustCompileFile(t, "testdata/spend-x-get-gift.json")

	t.Run("tie order", func(t *testing.T) {
		var ids []string
		for i := 0; i < aptos.Len(); i++ {
			ids = append(ids, aptos.Rule(i).ID)
		}
		want := []string{"X", "Y", "MEAL-DEAL", "THIRD-VISIT", "SPEND50-SAVE5", "CAP-200", "WELCOME-15"}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("tie order %v, want %v", ids, want)
		}
	})

	t.Run("buy x get y slots", func(t *testing.T) {
		i, _ := aptos.Lookup("X")
		r := aptos.Rule(i)
		if len(r.Pattern) != 2 || r.Pattern[0].Role != RoleQualifier || r.Pattern[0].Qty != 2 ||
			r.Pattern[1].Role != RoleTarget || r.Pattern[1].Pick != PickCheapest {
			t.Fatalf("pattern %+v", r.Pattern)
		}
		if r.Benefit.Type != PercentOff || r.Benefit.SlotIndex != 1 || r.Benefit.BasisPoint != 10000 {
			t.Fatalf("benefit %+v", r.Benefit)
		}
		if r.Policy.RepeatMax != 0 {
			t.Fatalf("item rule repeat default should be unlimited, got %d", r.Policy.RepeatMax)
		}
	})

	t.Run("bundle and order defaults", func(t *testing.T) {
		i, _ := aptos.Lookup("MEAL-DEAL")
		if r := aptos.Rule(i); r.Benefit.Type != BundlePrice || r.Benefit.SlotIndex != -1 || len(r.Pattern) != 3 {
			t.Fatalf("bundle %+v", r)
		}
		i, _ = aptos.Lookup("SPEND50-SAVE5")
		r := aptos.Rule(i)
		if !r.Benefit.Type.IsOrder() || r.Policy.RepeatMax != 1 || r.Requires == nil || r.Requires.Lo != 5000 {
			t.Fatalf("order threshold %+v", r)
		}
		if aptos.CartWideRules() != 2 || aptos.FallbackRules() != 0 {
			t.Fatalf("cart-wide %d fallback %d", aptos.CartWideRules(), aptos.FallbackRules())
		}
	})

	t.Run("stages", func(t *testing.T) {
		for _, tc := range []struct {
			s         *Snapshot
			id        string
			needFacts bool
			elig      bool
		}{
			{aptos, "THIRD-VISIT", true, true},
			{aptos, "WELCOME-15", true, false}, // rolling 30-day limit
			{aptos, "Y", false, false},
			{beyond, "BURGER3_DESSERT50", true, true},
			{beyond, "WEEKDAY-LUNCH", true, true},
			{beyond, "PIZZA-TIER-3", false, false},
			{extra, "BIG-BASKET", false, true},
		} {
			i, ok := tc.s.Lookup(tc.id)
			if !ok {
				t.Fatalf("%s missing", tc.id)
			}
			r := tc.s.Rule(i)
			if r.NeedsCustomerFacts() != tc.needFacts || (r.Eligibility != nil) != tc.elig {
				t.Errorf("%s: needFacts=%v elig=%v", tc.id, r.NeedsCustomerFacts(), r.Eligibility != nil)
			}
		}
		i, _ := aptos.Lookup("WELCOME-15")
		if l := aptos.Rule(i).Policy.Limit; l == nil || l.Count != 1 || l.WindowHours != 720 {
			t.Fatalf("WELCOME-15 limit %+v", l)
		}
		i, _ = extra.Lookup("SPEND100-FREE-COOKIE")
		if r := extra.Rule(i); r.Requires == nil || r.Requires.Lo != 10000 || r.Pattern[0].Pick != PickCheapest {
			t.Fatalf("spend-x-get-gift %+v", r)
		}
	})

	t.Run("candidates", func(t *testing.T) {
		got := candidateIDs(aptos, line(item("tee", "shirts", 2000), 2))
		want := []string{"X", "Y", "THIRD-VISIT", "SPEND50-SAVE5", "WELCOME-15"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("shirt cart candidates %v, want %v", got, want)
		}
		got = candidateIDs(beyond, line(item("marg", "pizza", 900), 5), line(item("cola", "drinks", 200), 1))
		want = []string{"PIZZA-TIER-5", "PIZZA-TIER-3"} // WEEKDAY-LUNCH is keyed by its mains slot
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pizza cart candidates %v, want %v", got, want)
		}
		got = candidateIDs(beyond, line(item("steak", "mains", 30000), 1), line(item("cola", "drinks", 200), 1))
		want = []string{"WEEKDAY-LUNCH"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("lunch cart candidates %v, want %v", got, want)
		}
		esp := Item{SKU: "esp", Category: "drinks", UnitPrice: 300, Attrs: []Attr{{"drink", "espresso"}}}
		got = candidateIDs(extra, line(esp, 1))
		want = []string{"ESPRESSO-HAPPY-HOUR", "BIG-BASKET"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("espresso cart candidates %v, want %v", got, want)
		}
		cookie := Item{SKU: "ck", Category: "bakery", UnitPrice: 150, Tags: []string{"sweet", "cookie"}}
		got = candidateIDs(extra, line(cookie, 1))
		want = []string{"SPEND100-FREE-COOKIE", "BIG-BASKET"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cookie cart candidates %v, want %v", got, want)
		}
	})
}

type fixture struct {
	name, checkedBy, expectPath, expect string
	document                            []byte
}

// loadFixtures reads docs/schema/invalid, slicing each document out of the
// file with its exact bytes (so 4000.0 stays 4000.0).
func loadFixtures(t *testing.T) []fixture {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(schemaDir, "invalid/*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	var out []fixture
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		root, err := parseJSON(b)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		fx := fixture{name: strings.TrimSuffix(filepath.Base(f), ".json")}
		for _, m := range root.obj {
			switch m.key {
			case "checked_by":
				fx.checkedBy = m.val.str
			case "expect_path":
				fx.expectPath = m.val.str
			case "expect":
				fx.expect = m.val.str
			case "document":
				fx.document = b[m.val.off:m.val.end]
			}
		}
		out = append(out, fx)
	}
	return out
}

// historyFixtures need earlier rule versions and run in the publish phase.
var historyFixtures = map[string]bool{"compiler-limit-key-changed": true}

// Every Phase 0 invalid fixture is rejected by the Go compiler. Compiler
// fixtures match path and reason exactly; schema fixtures (whose expected
// path is where JSON Schema reports) must produce an error at that path or
// below it.
func TestPhase0InvalidFixtures(t *testing.T) {
	n := 0
	for _, fx := range loadFixtures(t) {
		if historyFixtures[fx.name] {
			continue
		}
		n++
		t.Run(fx.name, func(t *testing.T) {
			_, err := Compile(fx.document)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want ValidationError, got %v", err)
			}
			for _, fe := range ve.Errors {
				switch fx.checkedBy {
				case "compiler":
					if fe.Path == fx.expectPath && fe.Reason == fx.expect {
						return
					}
				case "schema":
					if fe.Path == fx.expectPath || strings.HasPrefix(fe.Path, fx.expectPath+"/") {
						return
					}
				}
			}
			t.Fatalf("no error at %s (%q); got %v", fx.expectPath, fx.expect, ve.Errors)
		})
	}
	if n != 26 {
		t.Fatalf("ran %d fixtures, want 26 (16 schema + 10 compiler)", n)
	}
}
