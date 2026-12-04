package rules

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// FuzzCompile: Compile never panics; it either fails with a typed error or
// returns a snapshot whose rules satisfy the schema invariants and whose
// canonical bytes compile back to identical bytes and checksum.
func FuzzCompile(f *testing.F) {
	for _, pat := range []string{
		filepath.Join(schemaDir, "examples/*.json"),
		"testdata/*.json",
	} {
		files, _ := filepath.Glob(pat)
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				f.Fatal(err)
			}
			f.Add(b)
		}
	}
	f.Add([]byte(setJSON(eligRule(`{"any":[{"time_of_day":{"from":"22:00","to":"02:00"}},{"not":{"cart.qty":{"select":{"tags":{"all":["a","b"]}},"lte":3}}}]}`))))
	f.Add([]byte(setJSON(selRule(`{"all":[{"attribute":{"name":"n","eq":"v"}},{"unit_price":{"gt":5,"lt":9}}]}`))))
	f.Add([]byte(`{"schema_version":1,"rules":[{"id":"😀"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := Compile(data)
		if err != nil {
			var pe *ParseError
			var ve *ValidationError
			if !errors.As(err, &pe) && !errors.As(err, &ve) {
				t.Fatalf("untyped error %T: %v", err, err)
			}
			if ve != nil && (len(ve.Errors) == 0 || len(ve.Errors) > MaxErrors) {
				t.Fatalf("%d errors", len(ve.Errors))
			}
			return
		}
		checkInvariants(t, s)
		c := s.Canonical()
		s2, err := Compile(c)
		if err != nil {
			t.Fatalf("canonical bytes rejected: %v\n%s", err, c)
		}
		if !bytes.Equal(s2.Canonical(), c) || s2.Checksum() != s.Checksum() {
			t.Fatalf("canonical round trip not reproducible:\n%s\n%s", c, s2.Canonical())
		}
	})
}

func checkInvariants(t *testing.T, s *Snapshot) {
	t.Helper()
	if s.Len() < 1 || s.Len() > MaxRules || s.FallbackRules() > MaxFallbackRules {
		t.Fatalf("rules %d fallback %d", s.Len(), s.FallbackRules())
	}
	for i := 0; i < s.Len(); i++ {
		r := s.Rule(i)
		if i > 0 {
			p := s.Rule(i - 1)
			if p.Policy.Priority < r.Policy.Priority || (p.Policy.Priority == r.Policy.Priority && p.ID >= r.ID) {
				t.Fatalf("not in tie order: %s before %s", p.ID, r.ID)
			}
		}
		if !idRE.MatchString(r.ID) || !idRE.MatchString(r.LimitKey) || r.Name == "" || len(r.Pattern) > MaxSlots {
			t.Fatalf("rule %+v", r)
		}
		targets := 0
		for _, sl := range r.Pattern {
			if sl.Qty < 1 || sl.Qty > MaxSlotQty || sl.Selector == nil {
				t.Fatalf("slot %+v", sl)
			}
			if sl.Role == RoleTarget {
				targets++
			}
		}
		b := r.Benefit
		switch {
		case b.Type.IsOrder():
			if targets != 0 || r.Policy.RepeatMax != 1 {
				t.Fatalf("order rule %s: targets %d repeat %d", r.ID, targets, r.Policy.RepeatMax)
			}
		case b.Type == BundlePrice:
			if targets == 0 {
				t.Fatalf("bundle %s without target", r.ID)
			}
		default:
			if b.SlotIndex < 0 || r.Pattern[b.SlotIndex].Role != RoleTarget {
				t.Fatalf("benefit of %s does not reference a target slot", r.ID)
			}
		}
		if a := r.Availability; !a.From.IsZero() && !a.To.IsZero() && !a.From.Before(a.To) {
			t.Fatalf("window of %s reversed", r.ID)
		}
	}
}

// Concurrent lookups and stage-1 evaluations on one shared snapshot, each
// goroutine with its own scratch, agree with sequential results (run with
// -race).
func TestConcurrentLookups(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(schemaDir, "examples/aptos-templates.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := mustCompile(t, string(b))
	carts := [][]Line{
		{line(item("tee", "shirts", 2000), 2)},
		{line(item("cap", "hats", 900), 1), line(item("burger", "mains", 500), 1)},
		{line(item("fries", "sides", 300), 3), line(item("cola", "drinks", 200), 1)},
		nil,
	}
	ctx := evalCtx(t, EvalInput{At: noon, Location: time.UTC, Channel: "app", Facts: &CustomerFacts{VisitsThisMonth: 2}})
	want := make([][]int, len(carts))
	reasons := make([]Reason, s.Len())
	for i, c := range carts {
		want[i] = slices.Clone(s.Candidates(c, nil))
	}
	for i := range reasons {
		reasons[i] = s.Eligible(i, ctx)
	}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := s.NewScratch()
			for n := 0; n < 500; n++ {
				ci := (g + n) % len(carts)
				if got := s.Candidates(carts[ci], sc); !slices.Equal(got, want[ci]) {
					t.Errorf("cart %d: %v, want %v", ci, got, want[ci])
					return
				}
				for i := range reasons {
					if r := s.Eligible(i, ctx); r != reasons[i] {
						t.Errorf("rule %d: %q, want %q", i, r, reasons[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
