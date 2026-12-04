package rules

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

const (
	slotShirts = `[{"slot":"item","select":{"category":{"in":["shirts"]}},"qty":1,"role":"target"}]`
	pct40      = `{"type":"percent_off","slot":"item","basis_points":4000}`
)

// ruleJSON builds a valid rule and applies overrides as key, json pairs; an
// empty json removes the key.
func ruleJSON(kv ...string) string {
	keys := []string{"id", "name", "pattern", "benefit", "policy"}
	vals := map[string]string{"id": `"R1"`, "name": `"rule"`, "pattern": slotShirts, "benefit": pct40, "policy": `{"priority":1}`}
	for i := 0; i < len(kv); i += 2 {
		if _, ok := vals[kv[i]]; !ok {
			keys = append(keys, kv[i])
		}
		vals[kv[i]] = kv[i+1]
	}
	var parts []string
	for _, k := range keys {
		if vals[k] != "" {
			parts = append(parts, strconv.Quote(k)+":"+vals[k])
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func setJSON(rules ...string) string {
	return `{"schema_version":1,"rules":[` + strings.Join(rules, ",") + `]}`
}

func selRule(sel string) string {
	return ruleJSON("pattern", `[{"slot":"item","select":`+sel+`,"qty":1,"role":"target"}]`)
}

func eligRule(cond string) string { return ruleJSON("eligibility", cond) }

func repeatJSON(s string, n int, sep string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strings.ReplaceAll(s, "#", strconv.Itoa(i))
	}
	return strings.Join(parts, sep)
}

func validationErrors(t *testing.T, doc string) *ValidationError {
	t.Helper()
	_, err := Compile([]byte(doc))
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	return ve
}

// Each case checks the exact error path and the reason text.
func TestInvalidRuleSets(t *testing.T) {
	cases := []struct {
		name, doc, path, reason string
	}{
		// document shape
		{"unknown top-level field", `{"schema_version":1,"rules":[` + ruleJSON() + `],"extra":1}`, "/extra", "unknown field"},
		{"missing rules", `{"schema_version":1}`, "/rules", "required field is missing"},
		{"missing schema version", `{"rules":[` + ruleJSON() + `]}`, "/schema_version", "required field is missing"},
		{"empty rules", `{"schema_version":1,"rules":[]}`, "/rules", "at least one rule"},
		{"rules not an array", `{"schema_version":1,"rules":{}}`, "/rules", "must be an array, found object"},
		{"schema version 2", `{"schema_version":2,"rules":[` + ruleJSON() + `]}`, "/schema_version", "unsupported schema version 2"},
		{"schema version as string", `{"schema_version":"1","rules":[]}`, "/schema_version", "must be an integer, found string"},
		{"too many rules", setJSON(repeatJSON(`{}`, MaxRules+1, ",")), "/rules", "2001 rules; limit 2000"},
		{"rule not an object", setJSON(`[]`), "/rules/0", "must be an object"},
		// numbers
		{"integer above safe range", setJSON(ruleJSON("benefit", `{"type":"percent_off","slot":"item","basis_points":9007199254740992}`)), "/rules/0/benefit/basis_points", "integer outside the safe range"},
		{"integer below safe range", setJSON(ruleJSON("policy", `{"priority":-9007199254740992}`)), "/rules/0/policy/priority", "integer outside the safe range"},
		{"integer beyond int64", setJSON(ruleJSON("policy", `{"priority":99999999999999999999}`)), "/rules/0/policy/priority", "integer outside the safe range"},
		{"exponent", setJSON(ruleJSON("benefit", `{"type":"percent_off","slot":"item","basis_points":4e3}`)), "/rules/0/benefit/basis_points", "without an exponent"},
		{"priority out of range", setJSON(ruleJSON("policy", `{"priority":1001}`)), "/rules/0/policy/priority", "between -1000 and 1000"},
		{"amount_off zero", setJSON(ruleJSON("benefit", `{"type":"amount_off","slot":"item","amount":0}`)), "/rules/0/benefit/amount", "between 1 and 10000000000"},
		{"bundle above money max", setJSON(ruleJSON("benefit", `{"type":"bundle_price","amount":10000000001}`)), "/rules/0/benefit/amount", "between 0 and 10000000000"},
		{"repeat above limit", setJSON(ruleJSON("policy", `{"priority":1,"repeat":{"max":51}}`)), "/rules/0/policy/repeat/max", "between 1 and 50"},
		{"slot qty above limit", setJSON(ruleJSON("pattern", `[{"slot":"item","select":{"sku":{"in":["a"]}},"qty":21,"role":"target"}]`)), "/rules/0/pattern/0/qty", "between 1 and 20"},
		{"limit count zero", setJSON(ruleJSON("policy", `{"priority":1,"customer_limit":{"count":0,"window_hours":1}}`)), "/rules/0/policy/customer_limit/count", "between 1 and 100"},
		// strings, ids, enums
		{"empty name", setJSON(ruleJSON("name", `""`)), "/rules/0/name", "1 to 200 characters"},
		{"long exclusivity group", setJSON(ruleJSON("policy", `{"priority":1,"exclusivity_group":"`+strings.Repeat("g", 65)+`"}`)), "/rules/0/policy/exclusivity_group", "1 to 64 characters"},
		{"enabled not boolean", setJSON(ruleJSON("enabled", `"yes"`)), "/rules/0/enabled", "must be a boolean"},
		{"unknown template", setJSON(ruleJSON("template", `"mystery"`)), "/rules/0/template", "unknown template"},
		{"bad limit key", setJSON(ruleJSON("limit_key", `"-x"`)), "/rules/0/limit_key", "invalid limit_key"},
		{"bad slot name", setJSON(ruleJSON("pattern", `[{"slot":"Item","select":{"sku":{"in":["a"]}},"qty":1,"role":"target"}]`)), "/rules/0/pattern/0/slot", "invalid slot name"},
		{"unknown role", setJSON(ruleJSON("pattern", `[{"slot":"item","select":{"sku":{"in":["a"]}},"qty":1,"role":"bonus"}]`)), "/rules/0/pattern/0/role", "unknown role"},
		{"slot missing role", setJSON(ruleJSON("pattern", `[{"slot":"item","select":{"sku":{"in":["a"]}},"qty":1}]`)), "/rules/0/pattern/0/role", "required field is missing"},
		{"unknown benefit type", setJSON(ruleJSON("benefit", `{"type":"bogo"}`)), "/rules/0/benefit/type", "unknown benefit type"},
		{"field of another benefit type", setJSON(ruleJSON("benefit", `{"type":"amount_off","slot":"item","amount":5,"basis_points":10}`)), "/rules/0/benefit/basis_points", "unknown field for benefit type amount_off"},
		{"benefit missing field", setJSON(ruleJSON("benefit", `{"type":"percent_off","slot":"item"}`)), "/rules/0/benefit/basis_points", "required field is missing"},
		{"customer limit missing window", setJSON(ruleJSON("policy", `{"priority":1,"customer_limit":{"count":1}}`)), "/rules/0/policy/customer_limit/window_hours", "required field is missing"},
		// times and availability
		{"fractional seconds", setJSON(ruleJSON("availability", `{"from":"2027-01-01T00:00:00.5Z"}`)), "/rules/0/availability/from", "second precision"},
		{"not a time", setJSON(ruleJSON("availability", `{"to":"tomorrow"}`)), "/rules/0/availability/to", "must be an RFC 3339 time"},
		{"wildcard with values", setJSON(ruleJSON("availability", `{"branches":["*","B1"]}`)), "/rules/0/availability/branches", `"*" must be the only entry`},
		{"unknown availability field", setJSON(ruleJSON("availability", `{"regions":["eu"]}`)), "/rules/0/availability/regions", "unknown field"},
		{"bad day", setJSON(eligRule(`{"day_of_week":{"in":["funday"]}}`)), "/rules/0/eligibility/day_of_week/in", `unknown day "funday"`},
		{"hour 24", setJSON(eligRule(`{"time_of_day":{"from":"24:00","to":"02:00"}}`)), "/rules/0/eligibility/time_of_day/from", "must be a time of day"},
		{"empty time window", setJSON(eligRule(`{"time_of_day":{"from":"10:00","to":"10:00"}}`)), "/rules/0/eligibility/time_of_day", "from and to must differ"},
		// comparisons
		{"empty comparison", setJSON(eligRule(`{"cart.gross_subtotal":{}}`)), "/rules/0/eligibility/cart.gross_subtotal", "needs at least one comparison"},
		{"empty range", setJSON(eligRule(`{"customer.visits_this_month":{"gte":5,"lt":5}}`)), "/rules/0/eligibility/customer.visits_this_month", "range is empty"},
		{"unknown comparison", setJSON(eligRule(`{"cart.gross_subtotal":{"ne":5}}`)), "/rules/0/eligibility/cart.gross_subtotal/ne", "unknown field"},
		{"cart.qty without bound", setJSON(eligRule(`{"cart.qty":{"select":{"sku":{"in":["a"]}}}}`)), "/rules/0/eligibility/cart.qty", "needs gte or lte"},
		{"cart.qty without select", setJSON(eligRule(`{"cart.qty":{"gte":2}}`)), "/rules/0/eligibility/cart.qty/select", "required field is missing"},
		// cross-stage references
		{"context condition in selector", setJSON(selRule(`{"branch":{"in":["B1"]}}`)), "/rules/0/pattern/0/select/branch", "context condition (stage 1); move it to eligibility"},
		{"subtotal in selector", setJSON(selRule(`{"items_subtotal":{"gte":1}}`)), "/rules/0/pattern/0/select/items_subtotal", "stage 3 condition"},
		{"selector in eligibility", setJSON(eligRule(`{"all":[{"sku":{"in":["a"]}}]}`)), "/rules/0/eligibility/all/0/sku", "item selector (stage 2)"},
		{"selector in requires", setJSON(ruleJSON("requires", `{"category":{"in":["a"]}}`)), "/rules/0/requires/category", "item selector (stage 2); move it to pattern"},
		{"context condition in requires", setJSON(ruleJSON("requires", `{"channel":{"in":["app"]}}`)), "/rules/0/requires/channel", "context condition (stage 1)"},
		{"unknown condition", setJSON(eligRule(`{"weather":{"in":["sunny"]}}`)), "/rules/0/eligibility/weather", "unknown field"},
		// selectors
		{"empty selector", setJSON(selRule(`{}`)), "/rules/0/pattern/0/select", "exactly one key, found 0"},
		{"attribute eq and in", setJSON(selRule(`{"attribute":{"name":"size","eq":"L","in":["M"]}}`)), "/rules/0/pattern/0/select/attribute/in", "either eq or in"},
		{"attribute without value", setJSON(selRule(`{"attribute":{"name":"size"}}`)), "/rules/0/pattern/0/select/attribute", "needs eq or in"},
		{"tags without mode", setJSON(selRule(`{"tags":{}}`)), "/rules/0/pattern/0/select/tags", "exactly one key"},
		{"empty in value", setJSON(selRule(`{"sku":{"in":["a",""]}}`)), "/rules/0/pattern/0/select/sku/in/1", "must not be empty"},
		{"in list too long", setJSON(selRule(`{"sku":{"in":[` + repeatJSON(`"s#"`, 201, ",") + `]}}`)), "/rules/0/pattern/0/select/sku/in", "201 values; limit 200"},
		// complexity limits
		{"selector depth", setJSON(selRule(strings.Repeat(`{"not":`, 6) + `{"sku":{"in":["a"]}}` + strings.Repeat(`}`, 6))), "/rules/0/pattern/0/select", "nesting depth 7 exceeds limit 6"},
		{"condition nodes", setJSON(eligRule(`{"any":[` + repeatJSON(`{"branch":{"in":["B#"]}}`, 32, ",") + `]}`)), "/rules/0/eligibility", "33 nodes; limit 32"},
		{"selector leaves", setJSON(selRule(`{"any":[` + repeatJSON(`{"sku":{"in":["s#"]}}`, 17, ",") + `]}`)), "/rules/0/pattern/0/select", "17 leaves; limit 16"},
		// references
		{"order benefit repeats", setJSON(ruleJSON("pattern", "", "benefit", `{"type":"order_amount_off","amount":100}`, "policy", `{"priority":1,"repeat":{"max":2}}`)), "/rules/0/policy/repeat/max", "apply once per order"},
		{"bundle of qualifiers", setJSON(ruleJSON("pattern", `[{"slot":"a","select":{"sku":{"in":["a"]}},"qty":1,"role":"qualifier"}]`, "benefit", `{"type":"bundle_price","amount":100}`)), "/rules/0/pattern", "needs at least one target slot"},
		// fallback cap
		{"fallback cap", setJSON(repeatJSON(ruleJSON("id", `"F#"`, "pattern", `[{"slot":"item","select":{"unit_price":{"lte":500}},"qty":1,"role":"target"}]`), MaxFallbackRules+1, ",")), "/rules", "101 rules have no safe index key; limit 100: F0, F1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ve := validationErrors(t, tc.doc)
			for _, fe := range ve.Errors {
				if fe.Path == tc.path && strings.Contains(fe.Reason, tc.reason) {
					return
				}
			}
			t.Fatalf("no error at %s containing %q; got %v", tc.path, tc.reason, ve.Errors)
		})
	}
	if len(cases) < 50 {
		t.Fatalf("%d cases; need at least 50", len(cases))
	}
}

// Malformed JSON reports the byte offset, line and column.
func TestParseErrors(t *testing.T) {
	cases := []struct {
		name, doc      string
		line, col, off int
		msg            string
	}{
		{"trailing JSON", `{"schema_version":1} {}`, 1, 22, 21, "unexpected data after the top-level value"},
		{"duplicate key", "{\"schema_version\":1,\n \"schema_version\":1}", 2, 2, 22, `duplicate key "schema_version"`},
		{"invalid UTF-8", "{\"rules\":[\"\xff\"]}", 1, 12, 11, "invalid UTF-8 in string"},
		{"unpaired surrogate", `{"a":"\ud800"}`, 1, 7, 6, "unpaired surrogate"},
		{"control character", "{\"a\":\"x\ty\"}", 1, 8, 7, "control character in string"},
		{"leading zero", `{"a":01}`, 1, 7, 6, "expected ',' or '}' in object"},
		{"unterminated", `{"a":`, 1, 6, 5, "unexpected end of input"},
		{"bare word", `{"a":nope}`, 1, 6, 5, "invalid literal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile([]byte(tc.doc))
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("want ParseError, got %v", err)
			}
			if pe.Line != tc.line || pe.Column != tc.col || pe.Offset != tc.off || !strings.Contains(pe.Msg, tc.msg) {
				t.Fatalf("got %+v, want line %d col %d off %d %q", pe, tc.line, tc.col, tc.off, tc.msg)
			}
		})
	}
	t.Run("nesting bound", func(t *testing.T) {
		_, err := Compile([]byte(strings.Repeat("[", 100000)))
		var pe *ParseError
		if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "nesting deeper than 64") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestPayloadLimitBeforeDecoding(t *testing.T) {
	doc := make([]byte, MaxPayloadBytes+1) // not even JSON: size is checked first
	ve := validationErrors(t, string(doc))
	if len(ve.Errors) != 1 || !strings.Contains(ve.Errors[0].Reason, "limit 1048576") {
		t.Fatalf("got %v", ve.Errors)
	}
}

// Independent errors are all reported, in document order then field order,
// and identically on every run.
func TestMultipleErrorsStableOrder(t *testing.T) {
	doc := setJSON(
		ruleJSON("name", `""`, "policy", `{"priority":5000}`),
		ruleJSON("id", `"R2"`, "pattern", `[{"slot":"item","select":{"sku":{"in":["a"]}},"qty":0,"role":"target"}]`),
		ruleJSON("id", `"R1"`),
	)
	want := []string{"/rules/0/name", "/rules/0/policy/priority", "/rules/1/pattern/0/qty", "/rules/2/id"}
	for run := 0; run < 3; run++ {
		ve := validationErrors(t, doc)
		var got []string
		for _, fe := range ve.Errors {
			got = append(got, fe.Path)
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("run %d: paths %v, want %v", run, got, want)
		}
	}
}

func TestErrorTruncation(t *testing.T) {
	bad := ruleJSON("id", `"R#"`, "name", `""`, "policy", `{"priority":5000}`) // 2 errors per rule
	ve := validationErrors(t, setJSON(repeatJSON(bad, 60, ",")))
	if len(ve.Errors) != MaxErrors || !ve.Truncated {
		t.Fatalf("%d errors, truncated=%v", len(ve.Errors), ve.Truncated)
	}
	ve = validationErrors(t, setJSON(repeatJSON(bad, 50, ",")))
	if len(ve.Errors) != 100 || ve.Truncated {
		t.Fatalf("exactly 100: %d errors, truncated=%v", len(ve.Errors), ve.Truncated)
	}
	if p := (FieldError{Path: "/rules/3/pattern/1/select/all/0"}).DottedPath(); p != "rules[3].pattern[1].select.all[0]" {
		t.Fatalf("dotted path %q", p)
	}
}
