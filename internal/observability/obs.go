package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Enabled reports whether observability is active (P3_OBSERVABILITY != "off").
func Enabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("P3_OBSERVABILITY")))
	return v != "off" && v != "false" && v != "0"
}

// InitLogger configures the default slog JSON logger from P3_LOG_LEVEL.
func InitLogger(w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	var lvl slog.Level
	switch strings.TrimSpace(strings.ToLower(os.Getenv("P3_LOG_LEVEL"))) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	l := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl}))
	slog.SetDefault(l)
	return l
}

// DefaultBuckets are fixed latency buckets in seconds covering µs to seconds.
var DefaultBuckets = []float64{
	0.00005, 0.0001, 0.00025, 0.0005,
	0.001, 0.002, 0.005, 0.01, 0.02, 0.035, 0.05, 0.1, 0.25, 0.5, 1, 2, 5,
}

// Histogram is a lock-free fixed-bucket latency histogram.
type Histogram struct {
	name    string
	help    string
	buckets []float64
	counts  []atomic.Uint64 // len(buckets)+1 (+Inf at the end)
	sumNs   atomic.Uint64
	total   atomic.Uint64
}

func newHistogram(name, help string, buckets []float64) *Histogram {
	b := make([]float64, len(buckets))
	copy(b, buckets)
	return &Histogram{
		name:    name,
		help:    help,
		buckets: b,
		counts:  make([]atomic.Uint64, len(b)+1),
	}
}

// Observe records a duration in the histogram with zero heap allocations.
func (h *Histogram) Observe(d time.Duration) {
	if h == nil || d < 0 {
		return
	}
	sec := d.Seconds()
	idx := len(h.buckets)
	for i, bound := range h.buckets {
		if sec <= bound {
			idx = i
			break
		}
	}
	h.counts[idx].Add(1)
	h.sumNs.Add(uint64(d.Nanoseconds()))
	h.total.Add(1)
}

func (h *Histogram) writePrometheus(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	var cum uint64
	for i, bound := range h.buckets {
		cum += h.counts[i].Load()
		fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", h.name, bound, cum)
	}
	cum += h.counts[len(h.buckets)].Load()
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", h.name, cum)
	fmt.Fprintf(w, "%s_sum %.9f\n", h.name, float64(h.sumNs.Load())/1e9)
	fmt.Fprintf(w, "%s_count %d\n", h.name, h.total.Load())
}

// CounterVec is a concurrency-safe labeled counter.
type CounterVec struct {
	name   string
	help   string
	labels []string
	mu     sync.RWMutex
	values map[string]*atomic.Uint64
}

func newCounterVec(name, help string, labels ...string) *CounterVec {
	return &CounterVec{
		name:   name,
		help:   help,
		labels: labels,
		values: make(map[string]*atomic.Uint64),
	}
}

// Inc increments the counter for the given label values.
func (c *CounterVec) Inc(vals ...string) {
	if c == nil || len(vals) != len(c.labels) {
		return
	}
	key := strings.Join(vals, "\x00")
	c.mu.RLock()
	ctr := c.values[key]
	c.mu.RUnlock()
	if ctr != nil {
		ctr.Add(1)
		return
	}
	c.mu.Lock()
	ctr = c.values[key]
	if ctr == nil {
		ctr = &atomic.Uint64{}
		c.values[key] = ctr
	}
	c.mu.Unlock()
	ctr.Add(1)
}

func (c *CounterVec) writePrometheus(w io.Writer) {
	c.mu.RLock()
	keys := make([]string, 0, len(c.values))
	for k := range c.values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c.mu.RUnlock()
	if len(keys) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", c.name, c.help, c.name)
	for _, k := range keys {
		c.mu.RLock()
		v := c.values[k].Load()
		c.mu.RUnlock()
		parts := strings.Split(k, "\x00")
		var lb strings.Builder
		lb.WriteByte('{')
		for i, name := range c.labels {
			if i > 0 {
				lb.WriteByte(',')
			}
			fmt.Fprintf(&lb, "%s=%q", name, parts[i])
		}
		lb.WriteByte('}')
		fmt.Fprintf(w, "%s%s %d\n", c.name, lb.String(), v)
	}
}

// GaugeSample is a point-in-time gauge emitted by a stats callback.
type GaugeSample struct {
	Name   string
	Help   string
	Value  float64
	Labels map[string]string
}

// Registry holds all P3 metrics. A nil Registry is safe to use (no-op).
type Registry struct {
	enabled atomic.Bool

	// Budget stage histograms (seconds)
	StageGatewayAdmit       *Histogram
	StageDecodeValidate     *Histogram
	StageWorkerQueueWait    *Histogram
	StageCandidateRetrieval *Histogram
	StageEligibility        *Histogram
	StageSearch             *Histogram
	StageAllocationTrace    *Histogram
	StagePoolWait           *Histogram
	StageQuoteWrite         *Histogram
	StageEncode             *Histogram
	StageEndToEnd           *Histogram

	// Checkout stage histograms (seconds)
	CheckoutGateWait       *Histogram
	CheckoutPoolWait       *Histogram
	CheckoutCustomerLock   *Histogram
	CheckoutQuoteLock      *Histogram
	CheckoutRevocationWait *Histogram
	CheckoutPricing        *Histogram
	CheckoutWrite          *Histogram

	// Counters
	HTTPResponses    *CounterVec // route, status, code
	SignatureFails   *CounterVec // reason
	RateLimited      *CounterVec // principal_class
	PublishOutcomes  *CounterVec // outcome
	PrepareOutcomes  *CounterVec // outcome
	UnmappedErrors   atomic.Uint64
	ReplayMismatches atomic.Uint64

	histograms []*Histogram
	counters   []*CounterVec

	mu         sync.RWMutex
	collectors []func() []GaugeSample
}

// NewRegistry creates a Registry configured from P3_OBSERVABILITY.
func NewRegistry(enabled bool) *Registry {
	r := &Registry{
		StageGatewayAdmit:       newHistogram("p3_stage_gateway_admit_seconds", "Gateway admit, stamp, and route duration", DefaultBuckets),
		StageDecodeValidate:     newHistogram("p3_stage_decode_validate_seconds", "Request decode and validate duration", DefaultBuckets),
		StageWorkerQueueWait:    newHistogram("p3_stage_worker_queue_wait_seconds", "Replica worker queue wait duration", DefaultBuckets),
		StageCandidateRetrieval: newHistogram("p3_stage_candidate_retrieval_seconds", "Rule candidate lookup duration", DefaultBuckets),
		StageEligibility:        newHistogram("p3_stage_eligibility_seconds", "Stage 1 eligibility evaluation duration", DefaultBuckets),
		StageSearch:             newHistogram("p3_stage_search_seconds", "Branch-and-bound pricing search duration", DefaultBuckets),
		StageAllocationTrace:    newHistogram("p3_stage_allocation_trace_seconds", "Allocation and trace build duration", DefaultBuckets),
		StagePoolWait:           newHistogram("p3_stage_pool_wait_seconds", "DB pool acquire wait duration", DefaultBuckets),
		StageQuoteWrite:         newHistogram("p3_stage_quote_write_seconds", "Durable quote write duration", DefaultBuckets),
		StageEncode:             newHistogram("p3_stage_encode_seconds", "Response JSON encode duration", DefaultBuckets),
		StageEndToEnd:           newHistogram("p3_stage_end_to_end_seconds", "End-to-end request duration", DefaultBuckets),

		CheckoutGateWait:       newHistogram("p3_checkout_gate_wait_seconds", "Checkout per-customer gate wait duration", DefaultBuckets),
		CheckoutPoolWait:       newHistogram("p3_checkout_pool_wait_seconds", "Checkout DB pool wait duration", DefaultBuckets),
		CheckoutCustomerLock:   newHistogram("p3_checkout_customer_lock_seconds", "Checkout customer lock wait duration", DefaultBuckets),
		CheckoutQuoteLock:      newHistogram("p3_checkout_quote_lock_seconds", "Checkout quote lock wait duration", DefaultBuckets),
		CheckoutRevocationWait: newHistogram("p3_checkout_revocation_wait_seconds", "Checkout revocation lock wait duration", DefaultBuckets),
		CheckoutPricing:        newHistogram("p3_checkout_pricing_seconds", "Checkout reprice duration", DefaultBuckets),
		CheckoutWrite:          newHistogram("p3_checkout_write_seconds", "Checkout DB write duration", DefaultBuckets),

		HTTPResponses:   newCounterVec("p3_http_responses_total", "HTTP responses by route, status, and error code", "route", "status", "code"),
		SignatureFails:  newCounterVec("p3_signature_failures_total", "Replica HMAC signature failures", "reason"),
		RateLimited:     newCounterVec("p3_rate_limited_total", "Rate-limited requests by principal class", "principal_class"),
		PublishOutcomes: newCounterVec("p3_publish_outcomes_total", "Publish outcomes", "outcome"),
		PrepareOutcomes: newCounterVec("p3_prepare_outcomes_total", "Prepare outcomes", "outcome"),
	}
	r.enabled.Store(enabled)
	r.histograms = []*Histogram{
		r.StageGatewayAdmit, r.StageDecodeValidate, r.StageWorkerQueueWait,
		r.StageCandidateRetrieval, r.StageEligibility, r.StageSearch,
		r.StageAllocationTrace, r.StagePoolWait, r.StageQuoteWrite,
		r.StageEncode, r.StageEndToEnd,
		r.CheckoutGateWait, r.CheckoutPoolWait, r.CheckoutCustomerLock,
		r.CheckoutQuoteLock, r.CheckoutRevocationWait, r.CheckoutPricing, r.CheckoutWrite,
	}
	r.counters = []*CounterVec{
		r.HTTPResponses, r.SignatureFails, r.RateLimited, r.PublishOutcomes, r.PrepareOutcomes,
	}
	return r
}

// Active reports whether recording is enabled.
func (r *Registry) Active() bool { return r != nil && r.enabled.Load() }

// SetEnabled toggles metric recording at runtime.
func (r *Registry) SetEnabled(v bool) {
	if r != nil {
		r.enabled.Store(v)
	}
}

// RegisterCollector adds a point-in-time gauge collector scraped on /metrics.
func (r *Registry) RegisterCollector(fn func() []GaugeSample) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	r.collectors = append(r.collectors, fn)
	r.mu.Unlock()
}

// WritePrometheus writes all metrics in Prometheus text exposition format.
func (r *Registry) WritePrometheus(w io.Writer) {
	if r == nil {
		return
	}
	for _, h := range r.histograms {
		h.writePrometheus(w)
	}
	for _, c := range r.counters {
		c.writePrometheus(w)
	}
	fmt.Fprintf(w, "# HELP p3_unmapped_errors_total Unmapped handler errors\n# TYPE p3_unmapped_errors_total counter\np3_unmapped_errors_total %d\n", r.UnmappedErrors.Load())
	fmt.Fprintf(w, "# HELP p3_replay_mismatches_total Quote replay mismatches\n# TYPE p3_replay_mismatches_total counter\np3_replay_mismatches_total %d\n", r.ReplayMismatches.Load())

	r.mu.RLock()
	cols := append([]func() []GaugeSample(nil), r.collectors...)
	r.mu.RUnlock()
	for _, fn := range cols {
		for _, g := range fn() {
			if g.Help != "" {
				fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", g.Name, g.Help, g.Name)
			}
			if len(g.Labels) == 0 {
				fmt.Fprintf(w, "%s %g\n", g.Name, g.Value)
				continue
			}
			keys := make([]string, 0, len(g.Labels))
			for k := range g.Labels {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var lb strings.Builder
			lb.WriteByte('{')
			for i, k := range keys {
				if i > 0 {
					lb.WriteByte(',')
				}
				fmt.Fprintf(&lb, "%s=%q", k, g.Labels[k])
			}
			lb.WriteByte('}')
			fmt.Fprintf(w, "%s%s %g\n", g.Name, lb.String(), g.Value)
		}
	}
}

// AdminHandler serves /metrics and /debug/pprof/* for the admin port.
func AdminHandler(r *Registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if r != nil {
			r.WritePrometheus(w)
		}
	})
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// TraceparentHeader is the signed W3C traceparent header propagated from
// gateway to replicas (covered by the P3-* HMAC signature).
const TraceparentHeader = "P3-Traceparent"

type traceCtxKey struct{}

// NewTraceparent generates a fresh W3C traceparent string ("00-<32hex>-<16hex>-01").
func NewTraceparent() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return "00-" + hex.EncodeToString(b[:16]) + "-" + hex.EncodeToString(b[16:]) + "-01"
}

// WithTraceparent stores traceparent in ctx.
func WithTraceparent(ctx context.Context, tp string) context.Context {
	if tp == "" {
		return ctx
	}
	return context.WithValue(ctx, traceCtxKey{}, tp)
}

// TraceparentFromContext returns the traceparent in ctx, or "".
func TraceparentFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(traceCtxKey{}).(string); ok {
		return v
	}
	return ""
}
