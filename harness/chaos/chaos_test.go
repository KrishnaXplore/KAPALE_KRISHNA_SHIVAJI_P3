package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPercentile95(t *testing.T) {
	if got := percentile95(nil); got != 0 {
		t.Fatalf("empty percentile95 = %v, want 0", got)
	}
	var ds []time.Duration
	for i := 1; i <= 100; i++ {
		ds = append(ds, time.Duration(i)*time.Millisecond)
	}
	if got := percentile95(ds); got != 96*time.Millisecond {
		t.Fatalf("percentile95 = %v, want 96ms", got)
	}
}

func TestSampleCartBodyAndDoJSON(t *testing.T) {
	var cart map[string]any
	if err := json.Unmarshal(sampleCartBody(), &cart); err != nil {
		t.Fatalf("sampleCartBody invalid json: %v", err)
	}
	if cart["branch"] != "B00" {
		t.Fatalf("unexpected branch: %v", cart["branch"])
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer svc-tok" {
			t.Errorf("missing auth header: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("Idempotency-Key") != "key-123" {
			t.Errorf("missing idempotency key: %q", r.Header.Get("Idempotency-Key"))
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"quote_id":"q_test"}`))
	}))
	defer srv.Close()

	code, raw, err := doJSON(context.Background(), srv.Client(), http.MethodPost, srv.URL+"/quotes", "svc-tok", "", "key-123", sampleCartBody())
	if err != nil {
		t.Fatalf("doJSON failed: %v", err)
	}
	if code != http.StatusCreated || !strings.Contains(string(raw), "q_test") {
		t.Fatalf("unexpected doJSON response: code=%d body=%s", code, string(raw))
	}
}
