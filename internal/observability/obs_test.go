package observability

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHistogramAndPrometheus(t *testing.T) {
	r := NewRegistry(true)
	r.StageEndToEnd.Observe(2 * time.Millisecond)
	r.StageSearch.Observe(500 * time.Microsecond)
	r.HTTPResponses.Inc("POST /quotes", "200", "ok")
	r.RateLimited.Inc("service")
	r.RegisterCollector(func() []GaugeSample {
		return []GaugeSample{{Name: "p3_facts_ready", Help: "Facts cache ready", Value: 1}}
	})

	var buf bytes.Buffer
	r.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		"p3_stage_end_to_end_seconds_count 1",
		"p3_stage_search_seconds_count 1",
		`p3_http_responses_total{route="POST /quotes",status="200",code="ok"} 1`,
		`p3_rate_limited_total{principal_class="service"} 1`,
		"p3_facts_ready 1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, out)
		}
	}
}

func TestAdminHandler(t *testing.T) {
	r := NewRegistry(true)
	h := AdminHandler(r)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("/debug/pprof/ status = %d", rec2.Code)
	}
}

func TestTraceparent(t *testing.T) {
	tp := NewTraceparent()
	if !strings.HasPrefix(tp, "00-") || len(tp) != 55 {
		t.Fatalf("bad traceparent %q", tp)
	}
	ctx := WithTraceparent(context.Background(), tp)
	if got := TraceparentFromContext(ctx); got != tp {
		t.Fatalf("got %q, want %q", got, tp)
	}
}

func BenchmarkHistogramObserve(b *testing.B) {
	r := NewRegistry(true)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r.StageEndToEnd.Observe(1500 * time.Microsecond)
	}
}
