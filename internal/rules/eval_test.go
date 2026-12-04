package rules

import (
	"testing"
	"time"
)

func mustCompile(t testing.TB, doc string) *Snapshot {
	t.Helper()
	s, err := Compile([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func evalCtx(t testing.TB, in EvalInput) *EvalContext {
	t.Helper()
	c, err := NewEvalContext(in)
	if err != nil {
		t.Fatal(err)
	}
	return &c
}

func reasonOf(t *testing.T, s *Snapshot, id string, in EvalInput) Reason {
	t.Helper()
	i, ok := s.Lookup(id)
	if !ok {
		t.Fatalf("no rule %s", id)
	}
	return s.Eligible(i, evalCtx(t, in))
}

var (
	noon  = time.Date(2027, 4, 14, 12, 0, 0, 0, time.UTC) // a Wednesday
	facts = &CustomerFacts{VisitsThisMonth: 2, Segments: []string{"gold"}}
)

func TestStage1EachReason(t *testing.T) {
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"OK"`),
		ruleJSON("id", `"OFF"`, "enabled", "false"),
		ruleJSON("id", `"WINDOW"`, "availability", `{"from":"2027-05-01T00:00:00Z"}`),
		ruleJSON("id", `"PLACE"`, "availability", `{"branches":["B2"],"channels":["app"]}`),
		ruleJSON("id", `"VISIT"`, "eligibility", `{"customer.visits_this_month":{"eq":2}}`),
		ruleJSON("id", `"ONCE"`, "policy", `{"priority":1,"customer_limit":{"count":1,"window_hours":720}}`),
		ruleJSON("id", `"BRANCH-COND"`, "eligibility", `{"not":{"branch":{"in":["B1"]}}}`),
	))
	base := EvalInput{At: noon, Location: time.UTC, Branch: "B1", Channel: "till", Facts: facts}
	for _, tc := range []struct {
		id   string
		in   func(EvalInput) EvalInput
		want Reason
	}{
		{"OK", nil, Eligible},
		{"OK", func(in EvalInput) EvalInput { in.Revoked = map[string]bool{"OK": true}; return in }, ReasonRevoked},
		{"OFF", nil, ReasonDisabled},
		{"WINDOW", nil, ReasonOutsideWindow},
		{"PLACE", nil, ReasonBranchOrChannel},
		{"PLACE", func(in EvalInput) EvalInput { in.Branch, in.Channel = "B2", "app"; return in }, Eligible},
		{"VISIT", nil, Eligible},
		{"VISIT", func(in EvalInput) EvalInput { in.Facts = nil; return in }, ReasonFactsUnavailable},
		{"ONCE", nil, Eligible},
		{"ONCE", func(in EvalInput) EvalInput {
			in.Facts = &CustomerFacts{Redemptions: map[string][]time.Time{"ONCE": {noon.Add(-24 * time.Hour)}}}
			return in
		}, ReasonLimitUsed},
		{"ONCE", func(in EvalInput) EvalInput { in.Facts = nil; return in }, ReasonFactsUnavailable},
		{"BRANCH-COND", nil, ReasonEligibilityFalse},                                 // a branch condition in eligibility is eligibility_false
		{"OK", func(in EvalInput) EvalInput { in.Facts = nil; return in }, Eligible}, // needs no facts
	} {
		in := base
		if tc.in != nil {
			in = tc.in(in)
		}
		if got := reasonOf(t, s, tc.id, in); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.id, got, tc.want)
		}
	}
}

// When several reasons apply, the highest-precedence one is returned.
func TestStage1Precedence(t *testing.T) {
	// Every cause applies at once; each step removes the one just reported.
	doc := setJSON(ruleJSON("id", `"ALL"`, "enabled", "false",
		"availability", `{"from":"2027-05-01T00:00:00Z","branches":["B9"]}`,
		"eligibility", `{"customer.visits_this_month":{"eq":9}}`,
		"policy", `{"priority":1,"customer_limit":{"count":1,"window_hours":1}}`))
	s := mustCompile(t, doc)
	in := EvalInput{At: noon, Location: time.UTC, Branch: "B1", Revoked: map[string]bool{"ALL": true}}
	steps := []Reason{ReasonRevoked, ReasonDisabled, ReasonOutsideWindow, ReasonBranchOrChannel, ReasonFactsUnavailable, ReasonLimitUsed, ReasonEligibilityFalse}
	for i, want := range steps {
		if got := reasonOf(t, s, "ALL", in); got != want {
			t.Fatalf("step %d: got %q, want %q", i, got, want)
		}
		switch want {
		case ReasonRevoked:
			in.Revoked = nil
		case ReasonDisabled:
			s = mustCompile(t, replaceOnce(doc, `"enabled":false`, `"enabled":true`))
		case ReasonOutsideWindow:
			in.At = time.Date(2027, 5, 2, 12, 0, 0, 0, time.UTC)
		case ReasonBranchOrChannel:
			in.Branch = "B9"
		case ReasonFactsUnavailable:
			in.Facts = &CustomerFacts{Redemptions: map[string][]time.Time{"ALL": {in.At.Add(-time.Minute)}}}
		case ReasonLimitUsed:
			in.Facts.Redemptions = nil
		}
	}
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	panic("not found: " + old)
}

// Missing facts are never zero visits: a rule for customers with zero
// visits is facts_unavailable, not eligible, when facts are not loaded.
func TestMissingFactsAreNotZero(t *testing.T) {
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"FIRST"`, "eligibility", `{"customer.visits_this_month":{"eq":0}}`),
		ruleJSON("id", `"NOT-GOLD"`, "eligibility", `{"not":{"customer.segment":{"in":["gold"]}}}`),
	))
	in := EvalInput{At: noon, Location: time.UTC}
	for _, id := range []string{"FIRST", "NOT-GOLD"} {
		if got := reasonOf(t, s, id, in); got != ReasonFactsUnavailable {
			t.Errorf("%s with no facts: %q", id, got)
		}
	}
	in.Facts = &CustomerFacts{}
	for _, id := range []string{"FIRST", "NOT-GOLD"} {
		if got := reasonOf(t, s, id, in); got != Eligible {
			t.Errorf("%s with known empty facts: %q", id, got)
		}
	}
}

// day_of_week and time_of_day use the business timezone, at the boundaries.
func TestBusinessTimezoneBoundaries(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata") // UTC+05:30
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"WEEKDAY"`, "eligibility", `{"day_of_week":{"in":["mon","tue","wed","thu","fri"]}}`),
		ruleJSON("id", `"LUNCH"`, "eligibility", `{"time_of_day":{"from":"12:00","to":"15:00"}}`),
		ruleJSON("id", `"LATE"`, "eligibility", `{"time_of_day":{"from":"22:00","to":"02:00"}}`),
	))
	at := func(local string) time.Time {
		t2, err := time.ParseInLocation("2006-01-02 15:04", local, kolkata)
		if err != nil {
			t.Fatal(err)
		}
		return t2.UTC() // the instant is passed in UTC; the context resolves the zone
	}
	for _, tc := range []struct {
		id, local string
		want      Reason
	}{
		{"WEEKDAY", "2027-04-16 23:59", Eligible},               // Friday night
		{"WEEKDAY", "2027-04-17 00:00", ReasonEligibilityFalse}, // Saturday (still Friday in UTC)
		{"WEEKDAY", "2027-04-19 00:00", Eligible},               // Monday
		{"LUNCH", "2027-04-14 11:59", ReasonEligibilityFalse},
		{"LUNCH", "2027-04-14 12:00", Eligible},
		{"LUNCH", "2027-04-14 14:59", Eligible},
		{"LUNCH", "2027-04-14 15:00", ReasonEligibilityFalse}, // half-open
		{"LATE", "2027-04-14 21:59", ReasonEligibilityFalse},
		{"LATE", "2027-04-14 22:00", Eligible},
		{"LATE", "2027-04-15 00:30", Eligible}, // wraps midnight
		{"LATE", "2027-04-15 02:00", ReasonEligibilityFalse},
	} {
		got := reasonOf(t, s, tc.id, EvalInput{At: at(tc.local), Location: kolkata})
		if got != tc.want {
			t.Errorf("%s at %s local: got %q, want %q", tc.id, tc.local, got, tc.want)
		}
	}
	if _, err := NewEvalContext(EvalInput{At: noon}); err == nil {
		t.Fatal("missing timezone must be rejected")
	}
}

// A resolved business time overrides At and Location (replay passes the
// saved values), is validated, and matches what Location would give.
func TestResolvedBusinessTime(t *testing.T) {
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"WEEKDAY"`, "eligibility", `{"day_of_week":{"in":["mon","tue","wed","thu","fri"]}}`),
		ruleJSON("id", `"LATE"`, "eligibility", `{"time_of_day":{"from":"22:00","to":"02:00"}}`),
	))
	fri2359 := &BusinessTime{Weekday: time.Friday, Minute: 23*60 + 59}
	sat0000 := &BusinessTime{Weekday: time.Saturday, Minute: 0}
	// At is a UTC Wednesday noon: the saved business time wins over it.
	if got := reasonOf(t, s, "WEEKDAY", EvalInput{At: noon, Location: time.UTC, Business: fri2359}); got != Eligible {
		t.Errorf("Friday 23:59: %q", got)
	}
	if got := reasonOf(t, s, "WEEKDAY", EvalInput{At: noon, Business: sat0000}); got != ReasonEligibilityFalse {
		t.Errorf("Saturday 00:00: %q", got)
	}
	if got := reasonOf(t, s, "LATE", EvalInput{At: noon, Business: sat0000}); got != Eligible {
		t.Errorf("LATE at 00:00: %q", got)
	}
	for _, bad := range []BusinessTime{{Weekday: 7}, {Weekday: -1}, {Minute: -1}, {Minute: 1440}} {
		if _, err := NewEvalContext(EvalInput{At: noon, Business: &bad}); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if kolkata, err := time.LoadLocation("Asia/Kolkata"); err == nil {
		at := time.Date(2027, 4, 16, 18, 29, 0, 0, time.UTC) // Fri 23:59 in Kolkata
		if bt := ResolveBusinessTime(at, kolkata); bt != *fri2359 {
			t.Errorf("resolved %+v", bt)
		}
	}
}

// Validity windows are half-open; limits free up at exactly window_hours.
func TestWindowAndLimitEdges(t *testing.T) {
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"APRIL"`, "availability", `{"from":"2027-04-01T00:00:00Z","to":"2027-05-01T00:00:00Z"}`),
		ruleJSON("id", `"TWICE"`, "limit_key", `"PROMO"`, "policy", `{"priority":1,"customer_limit":{"count":2,"window_hours":720}}`),
	))
	apr := time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)
	may := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at   time.Time
		want Reason
	}{{apr.Add(-time.Second), ReasonOutsideWindow}, {apr, Eligible}, {may.Add(-time.Second), Eligible}, {may, ReasonOutsideWindow}} {
		if got := reasonOf(t, s, "APRIL", EvalInput{At: tc.at, Location: time.UTC}); got != tc.want {
			t.Errorf("APRIL at %v: %q, want %q", tc.at, got, tc.want)
		}
	}
	window := 720 * time.Hour
	first, second := noon.Add(-window), noon.Add(-time.Hour)
	f := &CustomerFacts{Redemptions: map[string][]time.Time{"PROMO": {first, second}, "TWICE": {noon, noon}}}
	// The first redemption is exactly window_hours old, so only one counts.
	if got := reasonOf(t, s, "TWICE", EvalInput{At: noon, Location: time.UTC, Facts: f}); got != Eligible {
		t.Errorf("at exactly window_hours: %q", got)
	}
	if got := reasonOf(t, s, "TWICE", EvalInput{At: noon.Add(-time.Second), Location: time.UTC, Facts: f}); got != ReasonLimitUsed {
		t.Errorf("one second earlier: %q", got)
	}
}

func TestCartConditions(t *testing.T) {
	s := mustCompile(t, setJSON(
		ruleJSON("id", `"DRINKS5"`, "eligibility", `{"cart.qty":{"select":{"category":{"in":["drinks"]}},"gte":5}}`),
		ruleJSON("id", `"NO-ALCOHOL"`, "eligibility", `{"cart.qty":{"select":{"tags":{"any":["alcohol"]}},"lte":0}}`),
		ruleJSON("id", `"BIG"`, "eligibility", `{"cart.gross_subtotal":{"gte":10000}}`),
	))
	cola := Item{SKU: "cola", Category: "drinks", UnitPrice: 300}
	beer := Item{SKU: "beer", Category: "drinks", UnitPrice: 500, Tags: []string{"alcohol"}}
	for _, tc := range []struct {
		id    string
		lines []Line
		want  Reason
	}{
		{"DRINKS5", []Line{{cola, 4}}, ReasonEligibilityFalse},
		{"DRINKS5", []Line{{cola, 4}, {beer, 1}}, Eligible},
		{"NO-ALCOHOL", []Line{{cola, 4}}, Eligible},
		{"NO-ALCOHOL", []Line{{cola, 4}, {beer, 1}}, ReasonEligibilityFalse},
		{"BIG", []Line{{cola, 33}}, ReasonEligibilityFalse}, // 9,900
		{"BIG", []Line{{cola, 32}, {beer, 1}}, Eligible},    // 10,100
	} {
		if got := reasonOf(t, s, tc.id, EvalInput{At: noon, Location: time.UTC, Lines: tc.lines}); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.id, got, tc.want)
		}
	}
}
