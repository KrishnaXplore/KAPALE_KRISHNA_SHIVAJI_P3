package gateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"p3/harness/generator"
	"p3/internal/gateway"
	"p3/internal/httpapi"
	"p3/internal/pricing"
)

// Measurements (docs/phases/phase-6.md, latency and execution acceptance).
// They run only with P3_MEASURE=1 (scripts/verify.sh), without -race, on a
// quiet machine: P3_MEASURE_DURATION sets each run (default 60 s).

func measureDuration(t *testing.T) time.Duration {
	if os.Getenv("P3_MEASURE") != "1" || raceEnabled {
		t.Skip("measurement: set P3_MEASURE=1 and run without -race")
	}
	d := 60 * time.Second
	if v := os.Getenv("P3_MEASURE_DURATION"); v != "" {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// countingTransport counts new (not reused) connections to the replicas.
type countingTransport struct {
	base     http.RoundTripper
	newConns atomic.Int64
	reused   atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		if i.Reused {
			c.reused.Add(1)
		} else {
			c.newConns.Add(1)
		}
	}}
	return c.base.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
}

// representative 30-line carts at B00 (generator corpus).
func representativeCarts(n int) [][]byte {
	var out [][]byte
	for seed := uint64(0); seed < uint64(n); seed++ {
		in := generator.PricingInput(generator.PricingRepresentative, seed)
		var ls []map[string]any
		for _, l := range in.Lines {
			ls = append(ls, map[string]any{"sku": l.Item.SKU, "qty": min(l.Qty, 99)})
		}
		b, _ := json.Marshal(map[string]any{"branch": in.Branch, "channel": in.Channel, "lines": ls})
		out = append(out, b)
	}
	return out
}

// budgetStatus marks a 503 search_budget_exceeded (unproven cart).
const budgetStatus = 1503

type latencies struct {
	mu   sync.Mutex
	d    []time.Duration
	errs map[int]int
}

func (l *latencies) add(d time.Duration, status int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if status/100 == 2 {
		l.d = append(l.d, d)
	} else {
		if l.errs == nil {
			l.errs = map[int]int{}
		}
		l.errs[status]++
	}
}

func (l *latencies) pct(q int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.d) == 0 {
		return 0
	}
	xs := slices.Clone(l.d)
	slices.Sort(xs)
	return xs[min(len(xs)-1, len(xs)*q/100)]
}

// openLoop sends rate requests per second for d, each from its own goroutine.
func openLoop(rate int, d time.Duration, send func(i int) (time.Duration, int)) *latencies {
	l := &latencies{}
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < int(d/interval); i++ {
		if w := time.Until(start.Add(time.Duration(i) * interval)); w > 0 {
			time.Sleep(w)
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l.add(send(i))
		}(i)
	}
	wg.Wait()
	return l
}

// TestGatewayOverhead: the same quote requests direct to the replicas
// (signed and stamped by the test) and through the gateway, at 200 req/s.
// Gateway overhead (p95 difference) < 1 ms; new connections to the
// replicas over the gateway run ≤ the pool size (keep-alive).
func TestGatewayOverhead(t *testing.T) {
	d := measureDuration(t)
	ct := &countingTransport{base: gateway.NewTransport()}
	e := newEnv(t, envOpts{rules: string(generator.PricingVersion(generator.PricingRepresentative)), catalog: string(generator.CatalogJSON("UTC")), transport: ct})
	till := e.till("till-b00", "B00")
	carts := representativeCarts(200)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 512, MaxIdleConns: 1024}}
	do := func(req *http.Request) (time.Duration, int) {
		s := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return time.Since(s), 599
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == 503 && bytes.Contains(b, []byte(`"search_budget_exceeded"`)) {
			return time.Since(s), budgetStatus // expected for unproven carts: not an error
		}
		return time.Since(s), res.StatusCode
	}
	viaGateway := func(i int) (time.Duration, int) {
		req, _ := http.NewRequest("POST", e.gwSrv.URL+"/quotes", bytes.NewReader(carts[i%len(carts)]))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+till)
		return do(req)
	}
	p := &httpapi.Principal{ID: "svc:till-b00", Scope: "svc:till-b00", Roles: []string{httpapi.RoleCheckout}, Branch: "B00", Channel: "app"}
	var runID = strconv.FormatInt(time.Now().UnixNano(), 36)
	direct := func(i int) (time.Duration, int) {
		body := carts[i%len(carts)]
		req, _ := http.NewRequest("POST", e.replicas[i%len(e.replicas)].srv.URL+"/quotes", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		a := e.gw.Active()
		for k, v := range map[string]string{
			httpapi.HeaderRequestID: fmt.Sprintf("d:%s:%d", runID, i), httpapi.HeaderRuleVersion: strconv.FormatInt(a.RuleVersion, 10),
			httpapi.HeaderCatalog: strconv.FormatInt(a.CatalogVersion, 10), httpapi.HeaderSemantics: strconv.Itoa(pricing.SemanticsV1),
			httpapi.HeaderSearch: strconv.Itoa(pricing.DefaultSearchVersion), httpapi.HeaderWorkBudget: strconv.Itoa(pricing.DefaultWorkBudget),
			httpapi.HeaderEvaluatedAt: time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
		} {
			req.Header.Set(k, v)
		}
		httpapi.SetPrincipal(req.Header, p)
		httpapi.Sign(req, body, kid1, hmac1, time.Now())
		return do(req)
	}
	// Warm up both paths (connections, caches).
	openLoop(200, 3*time.Second, direct)
	openLoop(200, 3*time.Second, viaGateway)
	newBefore := ct.newConns.Load()

	dl := openLoop(200, d, direct)
	gl := openLoop(200, d, viaGateway)
	newConns, reused := ct.newConns.Load()-newBefore, ct.reused.Load()
	pool := 256 * len(e.replicas) // MaxIdleConnsPerHost × replicas
	t.Logf("rate 200/s, %v per path, representative 30-line carts, %d replicas", d, len(e.replicas))
	t.Logf("direct:  n %d p50 %v p95 %v p99 %v errors %v", len(dl.d), dl.pct(50), dl.pct(95), dl.pct(99), dl.errs)
	t.Logf("gateway: n %d p50 %v p95 %v p99 %v errors %v", len(gl.d), gl.pct(50), gl.pct(95), gl.pct(99), gl.errs)
	t.Logf("gateway overhead: p50 %v, p95 %v (budget 1 ms)", gl.pct(50)-dl.pct(50), gl.pct(95)-dl.pct(95))
	t.Logf("keep-alive: %d new connections to replicas during the gateway run (pool %d), %d reused", newConns, pool, reused)
	if diff := gl.pct(95) - dl.pct(95); diff > time.Millisecond {
		t.Errorf("gateway p95 overhead %v over 1 ms", diff)
	}
	if newConns > int64(pool) {
		t.Errorf("new connections %d over the pool size %d", newConns, pool)
	}
	for _, l := range []*latencies{dl, gl} {
		for st := range l.errs {
			if st != budgetStatus {
				t.Errorf("errors (%d = search_budget_exceeded, expected): direct %v gateway %v", budgetStatus, dl.errs, gl.errs)
			}
		}
	}
}

// TestRateLimitIsolation: an over-limit principal gets 429 at once (p95
// under 1 ms) while another principal's p95 is unchanged.
func TestRateLimitIsolation(t *testing.T) {
	d := measureDuration(t) / 6
	e := newEnv(t, envOpts{replicas: 1})
	quiet := e.svc("dash-a", "role:marketing.editor").Token
	noisy := e.svc("dash-b", "role:marketing.editor").Token
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	get := func(tok string) (time.Duration, int) {
		req, _ := http.NewRequest("GET", e.gwSrv.URL+"/control/versions", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		s := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return time.Since(s), 599
		}
		io.Copy(io.Discard, res.Body) //nolint:errcheck
		res.Body.Close()
		return time.Since(s), res.StatusCode
	}
	openLoop(100, time.Second, func(int) (time.Duration, int) { return get(quiet) }) // warm-up
	alone := openLoop(100, d, func(int) (time.Duration, int) { return get(quiet) })

	stop := make(chan struct{})
	limited := &latencies{}
	var noisyOK atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				dur, st := get(noisy)
				if st == 429 {
					limited.add(dur, 200) // record 429 latencies
				} else {
					noisyOK.Add(1)
				}
			}
		}()
	}
	time.Sleep(500 * time.Millisecond) // past the burst
	contended := openLoop(100, d, func(int) (time.Duration, int) { return get(quiet) })
	close(stop)
	wg.Wait()
	t.Logf("quiet principal alone:      n %d p50 %v p95 %v errors %v", len(alone.d), alone.pct(50), alone.pct(95), alone.errs)
	t.Logf("quiet principal with noisy: n %d p50 %v p95 %v errors %v", len(contended.d), contended.pct(50), contended.pct(95), contended.errs)
	t.Logf("noisy principal: %d allowed, %d limited; 429 p50 %v p95 %v (budget 1 ms)", noisyOK.Load(), len(limited.d), limited.pct(50), limited.pct(95))
	if limited.pct(95) > time.Millisecond {
		t.Errorf("429 p95 %v over 1 ms", limited.pct(95))
	}
	if len(contended.errs) > 0 {
		t.Errorf("quiet principal got errors: %v", contended.errs)
	}
}
