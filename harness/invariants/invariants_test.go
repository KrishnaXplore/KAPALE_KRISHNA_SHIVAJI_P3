package invariants

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"p3/internal/postgres/pgtest"
)

func TestParseReplayFlag(t *testing.T) {
	if n, err := ParseReplayFlag("200"); err != nil || n != 200 {
		t.Fatalf("200: got %d, %v", n, err)
	}
	if n, err := ParseReplayFlag("all"); err != nil || n != -1 {
		t.Fatalf("all: got %d, %v", n, err)
	}
	if n, err := ParseReplayFlag("ALL"); err != nil || n != -1 {
		t.Fatalf("ALL: got %d, %v", n, err)
	}
	for _, bad := range []string{"0", "-5", "abc", ""} {
		if _, err := ParseReplayFlag(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestValidateQuoteRow(t *testing.T) {
	trace := []byte(`{"trace":1}`)
	sum := sha256.Sum256(trace)
	goodHash := "sha256:" + hex.EncodeToString(sum[:])
	goodAlloc := `[{"line":0,"unit":0,"price":1000,"paid":800,"discounts":[["R1",200]]}]`

	if err := validateQuoteRow("q_1", 1000, 200, 0, 800, []byte(goodAlloc), trace, goodHash); err != nil {
		t.Fatalf("valid quote failed: %v", err)
	}
	if err := validateQuoteRow("q_1", 1000, 100, 0, 800, []byte(goodAlloc), trace, goodHash); err == nil {
		t.Error("expected mismatch on gross - item - order != total")
	}
	if err := validateQuoteRow("q_1", 1000, 200, 0, 800, []byte(goodAlloc), trace, "sha256:bad"); err == nil {
		t.Error("expected mismatch on trace_hash")
	}
	badAllocSum := `[{"line":0,"unit":0,"price":1000,"paid":700,"discounts":[["R1",300]]}]`
	if err := validateQuoteRow("q_1", 1000, 200, 0, 800, []byte(badAllocSum), trace, goodHash); err == nil {
		t.Error("expected mismatch on allocations paid sum != total")
	}
	badUnitDisc := `[{"line":0,"unit":0,"price":1000,"paid":800,"discounts":[["R1",150]]}]`
	if err := validateQuoteRow("q_1", 1000, 200, 0, 800, []byte(badUnitDisc), trace, goodHash); err == nil {
		t.Error("expected mismatch on unit discounts != price - paid")
	}
}

func TestInvariantsPostgresEmpty(t *testing.T) {
	db := pgtest.Open(t)
	rep, err := Check(context.Background(), db, Options{ReplayLimit: 200})
	if err != nil {
		t.Fatalf("Check on empty DB: %v", err)
	}
	if len(rep.Violations) != 0 {
		t.Fatalf("unexpected violations on empty DB: %v", rep.Violations)
	}
}
