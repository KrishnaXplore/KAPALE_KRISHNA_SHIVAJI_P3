package catalog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"p3/internal/rules"
)

const fixtures = "../../docs/schema/catalog"

func TestExampleDecodes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(fixtures, "examples", "menu.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if c.Timezone() != "Europe/London" || c.Location() == nil || c.Len() != 3 || !strings.HasPrefix(c.Checksum(), "sha256:") {
		t.Fatalf("%s %v %d %s", c.Timezone(), c.Location(), c.Len(), c.Checksum())
	}
	// The canonical form decodes to the same checksum (idempotent).
	again, err := Decode(c.Canonical())
	if err != nil || again.Checksum() != c.Checksum() {
		t.Fatalf("canonical round trip: %v %s %s", err, again.Checksum(), c.Checksum())
	}
}

// Every invalid fixture is rejected; decoder-level ones at their path.
func TestInvalidFixtures(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(fixtures, "invalid", "*.json"))
	if len(files) < 10 {
		t.Fatalf("%d fixtures", len(files))
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			raw, _ := os.ReadFile(f)
			var fx struct {
				CheckedBy  string          `json:"checked_by"`
				ExpectPath string          `json:"expect_path"`
				Document   json.RawMessage `json:"document"`
			}
			if err := json.Unmarshal(raw, &fx); err != nil {
				t.Fatal(err)
			}
			_, err := Decode(fx.Document)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("accepted (%v)", err)
			}
			if fx.CheckedBy != "decoder" {
				return // schema-level: the Go decoder rejects too (asserted above)
			}
			for _, e := range ve.Errors {
				if strings.HasPrefix(e.Path, fx.ExpectPath) {
					return
				}
			}
			t.Fatalf("no error at %s: %v", fx.ExpectPath, ve)
		})
	}
}

// Canonical form ignores authoring order and whitespace.
func TestCanonicalOrder(t *testing.T) {
	a := `{"schema_version":1,"timezone":"UTC","items":[
	  {"sku":"b","category":"x","brand":"","tags":["t2","t1"],"attributes":[{"name":"z","value":"1"},{"name":"a","value":"2"}],"prices":[{"branch":"B2","unit_price":5},{"branch":"B1","unit_price":4}]},
	  {"sku":"a","category":"y","brand":"k","prices":[{"branch":"B1","unit_price":0}]}]}`
	b := `{"items":[{"sku":"a","category":"y","brand":"k","prices":[{"branch":"B1","unit_price":0}]},{"sku":"b","category":"x","brand":"","tags":["t1","t2"],"attributes":[{"name":"a","value":"2"},{"name":"z","value":"1"}],"prices":[{"branch":"B1","unit_price":4},{"branch":"B2","unit_price":5}]}],"timezone":"UTC","schema_version":1}`
	ca, err := Decode([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	cb, err := Decode([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if ca.Checksum() != cb.Checksum() || string(ca.Canonical()) != string(cb.Canonical()) {
		t.Fatalf("\n%s\n%s", ca.Canonical(), cb.Canonical())
	}
}

func TestPricedLines(t *testing.T) {
	raw, _ := os.ReadFile(filepath.Join(fixtures, "examples", "menu.json"))
	c, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := c.PricedLines("B04", []SKULine{{"cola-l", 2}, {"shirt-blue", 1}, {"cola-l", 1}})
	if err != nil {
		t.Fatal(err)
	}
	want := []rules.Line{
		{Item: rules.Item{SKU: "cola-l", Category: "drinks", Brand: "fizz", Tags: []string{"cold"}, Attrs: []rules.Attr{{Name: "size", Value: "L"}}, UnitPrice: 300}, Qty: 2},
		{Item: rules.Item{SKU: "shirt-blue", Category: "shirts", Brand: "acme", Tags: []string{"cotton"}, UnitPrice: 2000}, Qty: 1},
		{Item: rules.Item{SKU: "cola-l", Category: "drinks", Brand: "fizz", Tags: []string{"cold"}, Attrs: []rules.Attr{{Name: "size", Value: "L"}}, UnitPrice: 300}, Qty: 1},
	}
	got, _ := json.Marshal(lines)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("\n got %s\nwant %s", got, exp)
	}
	if p, _ := c.PricedLines("B05", []SKULine{{"shirt-blue", 1}}); p[0].Item.UnitPrice != 2100 {
		t.Errorf("B05 price %d", p[0].Item.UnitPrice)
	}
	for name, tc := range map[string]struct {
		branch string
		lines  []SKULine
		want   error
	}{
		"unknown SKU":   {"B04", []SKULine{{"nope", 1}}, ErrUnknownSKU},
		"no price here": {"B05", []SKULine{{"cap", 1}}, ErrNoPrice},
		"zero qty":      {"B04", []SKULine{{"cap", 0}}, ErrInvalidLines},
	} {
		if _, err := c.PricedLines(tc.branch, tc.lines); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLimits(t *testing.T) {
	if _, err := Decode(make([]byte, MaxPayloadBytes+1)); err == nil {
		t.Error("oversized payload accepted")
	}
	ok := `{"schema_version":1,"timezone":"UTC","items":[{"sku":"a","category":"x","brand":"","prices":[{"branch":"B","unit_price":10000000000}]}]}`
	if _, err := Decode([]byte(ok)); err != nil {
		t.Errorf("10^10 rejected: %v", err)
	}
	for name, doc := range map[string]string{
		"exponent":  `{"schema_version":1,"timezone":"UTC","items":[{"sku":"a","category":"x","brand":"","prices":[{"branch":"B","unit_price":1e3}]}]}`,
		"trailing":  ok + `{}`,
		"local tz":  strings.Replace(ok, `"UTC"`, `"Local"`, 1),
		"version 2": strings.Replace(ok, `"schema_version":1`, `"schema_version":2`, 1),
		"no items":  `{"schema_version":1,"timezone":"UTC","items":[]}`,
		"ctrl char": strings.Replace(ok, `"x"`, `"x\u0001"`, 1),
	} {
		if _, err := Decode([]byte(doc)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// BenchmarkPricedLines: a 30-line cart against a 400-SKU catalog.
func BenchmarkPricedLines(b *testing.B) {
	var items []string
	for i := 0; i < 400; i++ {
		items = append(items, `{"sku":"s`+itoa(i)+`","category":"c`+itoa(i%40)+`","brand":"b","tags":["t"],"prices":[{"branch":"B00","unit_price":`+itoa(100+i)+`}]}`)
	}
	c, err := Decode([]byte(`{"schema_version":1,"timezone":"UTC","items":[` + strings.Join(items, ",") + `]}`))
	if err != nil {
		b.Fatal(err)
	}
	lines := make([]SKULine, 30)
	for i := range lines {
		lines[i] = SKULine{SKU: "s" + itoa(i*13%400), Qty: 1 + i%3}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := c.PricedLines("B00", lines); err != nil {
			b.Fatal(err)
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
