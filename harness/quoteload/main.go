// Command quoteload is the Phase 4 quote-write load test: an open-loop
// generator issues quotes at a fixed rate on the representative 30-line
// carts and reports, separately, pool wait, database write, write total
// (pool acquisition through durable commit: the 8 ms p95 target), pricing,
// successful throughput and errors. Each run is repeated with and without
// concurrent publishes on the same workload, so the effect of publishing
// and the run-to-run variation are both visible. Mode with-simulations
// (Phase 6) seeds 10,000 redeemed orders and runs draft simulations of
// them back to back on the simulation pool during the run.
//
//	go run ./harness/quoteload -database-url URL [-rate 200] [-duration 60s] [-repeats 2]
//	   [-modes steady,with-publishes,with-simulations] [-sim-orders 10000]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"p3/harness/generator"
	"p3/internal/catalog"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/postgres"
	"p3/internal/pricing"
	"p3/internal/quotes"
	"p3/internal/rules"
	"p3/migrations"
)

const targetP95 = 8 * time.Millisecond

func main() {
	url := flag.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL URL (migrated here if needed)")
	rate := flag.Int("rate", 200, "quotes per second (open loop)")
	duration := flag.Duration("duration", 60*time.Second, "measured duration of each run")
	warmup := flag.Duration("warmup", 5*time.Second, "unmeasured warm-up before the first run")
	repeats := flag.Int("repeats", 2, "runs per mode (run-to-run variation)")
	conns := flag.Int("conns", 16, "pool size")
	publishEvery := flag.Duration("publish-every", 5*time.Second, "publish interval in the with-publishes mode")
	modes := flag.String("modes", "steady,with-publishes", "comma-separated: steady, with-publishes, with-simulations")
	simOrders := flag.Int("sim-orders", 10000, "orders seeded and simulated in the with-simulations mode")
	flag.Parse()
	if *url == "" {
		fail(errors.New("no -database-url"))
	}
	ctx := context.Background()
	db, err := postgres.Open(ctx, *url, int32(*conns))
	if err != nil {
		fail(err)
	}
	defer db.Close()
	if _, err := postgres.Migrate(ctx, db, migrations.FS); err != nil {
		fail(err)
	}
	h := newHarness(db)
	if err := h.publish(ctx, true); err != nil {
		fail(err)
	}

	fmt.Printf("quoteload: rate %d/s, %v per run, %d runs per mode, pool %d, GOMAXPROCS %d, carts %s (%d lines), publish every %v\n",
		*rate, *duration, *repeats, *conns, runtime.GOMAXPROCS(0), generator.PricingRepresentative.Name, generator.PricingRepresentative.Lines, *publishEvery)
	h.run(ctx, "warm-up", *rate, *warmup, 0, false)
	want := strings.Split(*modes, ",")
	if slices.Contains(want, "with-simulations") {
		if err := h.seedOrders(ctx, *simOrders); err != nil {
			fail(err)
		}
	}

	var all []result
	for r := 0; r < *repeats; r++ {
		for _, mode := range want {
			name := fmt.Sprintf("%s #%d", mode, r+1)
			switch mode {
			case "steady":
				all = append(all, h.run(ctx, name, *rate, *duration, 0, true))
			case "with-publishes":
				all = append(all, h.run(ctx, name, *rate, *duration, *publishEvery, true))
			case "with-simulations":
				h.simulating = *simOrders
				all = append(all, h.run(ctx, name, *rate, *duration, 0, true))
				h.simulating = 0
			default:
				fail(fmt.Errorf("unknown mode %q", mode))
			}
		}
	}
	fmt.Println()
	fmt.Println("summary (write total = pool acquisition through durable commit; target p95 < 8ms):")
	met := true
	e2e := map[string][]time.Duration{}
	for _, mode := range want {
		var p95s []time.Duration
		for _, r := range all {
			if strings.HasPrefix(r.name, mode) {
				p95s = append(p95s, r.writeP95)
				e2e[mode] = append(e2e[mode], r.e2eP95)
				met = met && r.writeP95 < targetP95 && r.errors == 0
			}
		}
		lo, hi := slices.Min(p95s), slices.Max(p95s)
		fmt.Printf("  %-17s write-total p95 per run: %v (spread %v); end-to-end p95 per run: %v\n", mode, p95s, hi-lo, e2e[mode])
	}
	if base, sim := e2e["steady"], e2e["with-simulations"]; len(base) > 0 && len(sim) > 0 {
		b, s := slices.Max(base), slices.Max(sim)
		rise := 100 * (float64(s) - float64(b)) / float64(b)
		ok := rise <= 10
		fmt.Printf("  simulation isolation: quote end-to-end p95 %v → %v (%+.1f%%, limit +10%%): %v; %d simulations, %d carts each\n",
			b, s, rise, map[bool]string{true: "met", false: "NOT met"}[ok], h.sims.Load(), h.simCarts.Load())
		met = met && ok
	}
	s := h.store.Stats()
	fmt.Printf("  version store: active hits %d, cache hits %d, loads %d, coalesced %d\n", s.ActiveHits, s.CacheHits, s.Loads, s.Coalesced)
	if met {
		fmt.Println("RESULT: target met (every run: write-total p95 < 8ms, no errors)")
	} else {
		fmt.Println("RESULT: target NOT met")
		os.Exit(1)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "quoteload:", err)
	os.Exit(1)
}

type staticFacts int64

func (visits staticFacts) Facts(context.Context, string, time.Time) (quotes.Facts, bool, error) {
	return quotes.Facts{Facts: &rules.CustomerFacts{VisitsThisMonth: int64(visits)}, Revision: 1}, true, nil
}

type harness struct {
	db    *postgres.DB
	pub   *control.Publisher
	store *quotes.Store
	svc   *quotes.Service
	carts []quotes.Request
	rules []string // rule objects of the base version
	extra int      // extra (ineligible) rules added by publishes
	n     int
	runID string

	simulating int // > 0: run simulations of this many orders back to back
	sims       atomic.Int64
	simCarts   atomic.Int64
}

// seedOrders redeems n quotes (one customer each, so the per-customer gate
// never serializes them) to give simulations a 10,000-order history.
func (h *harness) seedOrders(ctx context.Context, n int) error {
	seedQuotes := *h.svc
	seedQuotes.Facts = staticFacts(0) // every seed customer starts without prior visits
	co := &checkout.Service{DB: h.db, Quotes: &seedQuotes}
	p := checkout.Principal{ID: "load", Scope: "load"}
	start := time.Now()
	var next atomic.Int64
	var firstErr atomic.Pointer[error]
	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n || firstErr.Load() != nil {
					return
				}
				if err := h.seedOrder(ctx, &seedQuotes, co, p, i); err != nil {
					firstErr.CompareAndSwap(nil, &err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := firstErr.Load(); err != nil {
		return fmt.Errorf("seeding orders: %w", *err)
	}
	fmt.Printf("seeded %d orders in %v\n", n, time.Since(start).Round(time.Millisecond))
	return nil
}

func (h *harness) seedOrder(ctx context.Context, qs *quotes.Service, co *checkout.Service, p checkout.Principal, i int) error {
	a := h.store.Active()
	key := fmt.Sprintf("%s-seed-%d", h.runID, i)
	for offset := range h.carts {
		req := h.carts[(i+offset)%len(h.carts)]
		req.CustomerID = "seed-" + key
		st := quotes.Stamp{CallerScope: p.Scope, RequestID: key,
			RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion, SemanticsVersion: pricing.SemanticsV1,
			SearchVersion: pricing.DefaultSearchVersion, EvaluatedAt: time.Now(), WorkBudget: pricing.DefaultWorkBudget}
		q, err := qs.Create(ctx, st, req)
		if errors.Is(err, pricing.ErrSearchBudget) {
			continue
		}
		if err != nil {
			return err
		}
		result, err := co.Redeem(ctx, p, key, checkout.RedeemRequest{QuoteID: q.Row.QuoteID, CustomerID: req.CustomerID})
		if err != nil {
			return err
		}
		if result.Response.Status != 200 || result.Response.Order == nil {
			return fmt.Errorf("seed %d redeem returned %d %s (%s)", i, result.Response.Status, result.Response.Code, result.Response.Reason)
		}
		return nil
	}
	return fmt.Errorf("no seed cart priced within budget for order %d", i)
}

// simulate runs draft simulations of the active rules back to back until
// stop, on the control service's bounded pool.
func (h *harness) simulate(ctx context.Context, stop <-chan struct{}) error {
	sim := &control.Service{DB: h.db, Quotes: h.svc}
	for _, spec := range []generator.PricingSpec{generator.PricingRepresentative, generator.PricingAdversarial} {
		for seed := uint64(1); seed <= 200; seed++ {
			in := generator.PricingInput(spec, seed)
			sim.Corpus = append(sim.Corpus, quotes.SimCart{Lines: in.Lines, Branch: in.Branch, Channel: in.Channel, At: in.At, Location: in.Location})
		}
	}
	doc := []byte(`{"schema_version":1,"rules":[` + strings.Join(h.rules, ",") + `]}`)
	d, err := sim.SaveDraft(ctx, "", "rules", doc, "quoteload")
	if err != nil {
		return err
	}
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		res, err := sim.Simulate(ctx, d, time.Now().Add(-24*time.Hour), h.simulating, "quoteload")
		if err != nil {
			return err
		}
		if res.Orders != h.simulating {
			return fmt.Errorf("simulation ran on %d historical orders, want %d", res.Orders, h.simulating)
		}
		h.sims.Add(1)
		h.simCarts.Store(int64(res.Carts))
	}
}

func newHarness(db *postgres.DB) *harness {
	spec := generator.PricingRepresentative
	h := &harness{db: db, pub: &control.Publisher{DB: db}, store: quotes.NewStore(db, 0), runID: fmt.Sprint(time.Now().UnixNano())}
	h.svc = &quotes.Service{DB: db, Store: h.store, Facts: staticFacts(2), Revocations: quotes.DBRevocations{DB: db}}
	for seed := uint64(0); seed < 200; seed++ {
		in := generator.PricingInput(spec, seed)
		req := quotes.Request{Branch: in.Branch, Channel: in.Channel, CustomerID: "cust"}
		for _, l := range in.Lines {
			req.Lines = append(req.Lines, catalog.SKULine{SKU: l.Item.SKU, Qty: l.Qty})
		}
		h.carts = append(h.carts, req)
	}
	doc := string(generator.PricingVersion(spec))
	_, body, _ := strings.Cut(doc, `"rules":[`)
	h.rules = []string{strings.TrimSuffix(body, "]}")}
	return h
}

// publish activates a new version: the first time both sides; then
// alternately the catalog (another timezone) or the rules (one more rule
// for another branch, so the priced workload stays matched).
func (h *harness) publish(ctx context.Context, first bool) error {
	h.n++
	req := control.Request{PublishID: fmt.Sprintf("load-%s-%d", h.runID, h.n), RequestedBy: "quoteload"}
	if first || h.n%2 == 0 {
		var extra []string
		for i := 0; i < h.extra; i++ {
			extra = append(extra, fmt.Sprintf(`{"id":"LX%04d","name":"x","availability":{"branches":["B19"]},`+
				`"pattern":[{"slot":"i","select":{"category":{"in":["c01"]}},"qty":1,"role":"target","pick":"any"}],`+
				`"benefit":{"type":"amount_off","slot":"i","amount":10},"policy":{"priority":1}}`, i))
		}
		req.Rules = []byte(`{"schema_version":1,"rules":[` + strings.Join(append(slices.Clone(h.rules), extra...), ",") + `]}`)
		h.extra++
	}
	if first || h.n%2 == 1 {
		req.Catalog = generator.CatalogJSON([]string{"Europe/London", "UTC"}[h.n%2])
	}
	if _, err := h.pub.Publish(ctx, req); err != nil {
		return err
	}
	_, err := h.store.Refresh(ctx)
	return err
}

type sample struct{ pricing, poolWait, write, total, e2e time.Duration }

type result struct {
	name     string
	writeP95 time.Duration
	e2eP95   time.Duration
	errors   int
}

func (h *harness) run(ctx context.Context, name string, rate int, d time.Duration, publishEvery time.Duration, report bool) result {
	var (
		mu        sync.Mutex
		samples   []sample
		errs      = map[string]int{}
		inflight  atomic.Int64
		peak      atomic.Int64
		wg        sync.WaitGroup
		publishes int
	)
	stop := make(chan struct{})
	simsBefore := h.sims.Load()
	if h.simulating > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.simulate(ctx, stop); err != nil {
				mu.Lock()
				errs["simulate: "+err.Error()]++
				mu.Unlock()
			}
		}()
	}
	if publishEvery > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(publishEvery)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					if err := h.publish(ctx, false); err != nil {
						mu.Lock()
						errs["publish: "+err.Error()]++
						mu.Unlock()
					} else {
						publishes++
					}
				}
			}
		}()
	}
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	n := int(d / interval)
	for i := 0; i < n; i++ {
		due := start.Add(time.Duration(i) * interval)
		if w := time.Until(due); w > 0 {
			time.Sleep(w)
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cur := inflight.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			defer inflight.Add(-1)
			a := h.store.Active()
			st := quotes.Stamp{CallerScope: "load", RequestID: fmt.Sprintf("%s-%s-%d", h.runID, name, i),
				RuleVersion: a.RuleVersion, CatalogVersion: a.CatalogVersion, SemanticsVersion: pricing.SemanticsV1,
				SearchVersion: pricing.DefaultSearchVersion, EvaluatedAt: time.Now(), WorkBudget: pricing.DefaultWorkBudget}
			t0 := time.Now()
			q, err := h.svc.Create(ctx, st, h.carts[i%len(h.carts)])
			e2e := time.Since(t0)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				key := err.Error()
				if errors.Is(err, pricing.ErrSearchBudget) {
					key = "search_budget_exceeded (503, not stored)"
				}
				errs[key]++
				return
			}
			samples = append(samples, sample{q.Timing.Pricing, q.Timing.PoolWait, q.Timing.Write, q.Timing.PoolWait + q.Timing.Write, e2e})
		}(i)
	}
	elapsed := time.Since(start)
	close(stop)
	wg.Wait()
	if h.simulating > 0 && h.sims.Load() == simsBefore {
		errs["no simulation completed during the run"]++
	}

	res := result{name: name}
	budget := 0
	for k, v := range errs {
		if strings.HasPrefix(k, "search_budget") {
			budget += v
		} else {
			res.errors += v
		}
	}
	pct := func(get func(sample) time.Duration) (p50, p95, p99, max time.Duration) {
		xs := make([]time.Duration, len(samples))
		for i, s := range samples {
			xs[i] = get(s)
		}
		slices.Sort(xs)
		if len(xs) == 0 {
			return
		}
		at := func(q int) time.Duration { return xs[min(len(xs)-1, len(xs)*q/100)] }
		return at(50), at(95), at(99), xs[len(xs)-1]
	}
	_, res.writeP95, _, _ = pct(func(s sample) time.Duration { return s.total })
	_, res.e2eP95, _, _ = pct(func(s sample) time.Duration { return s.e2e })
	if !report {
		return res
	}
	fmt.Printf("\n== %s: %d sent in %v, %d stored (%.1f/s), %d over search budget (expected: unproven carts), %d errors, %d publishes, peak in-flight %d\n",
		name, n, elapsed.Round(time.Millisecond), len(samples), float64(len(samples))/elapsed.Seconds(), budget, res.errors, publishes, peak.Load())
	for _, m := range []struct {
		label string
		get   func(sample) time.Duration
	}{
		{"pool wait", func(s sample) time.Duration { return s.poolWait }},
		{"db write", func(s sample) time.Duration { return s.write }},
		{"write total", func(s sample) time.Duration { return s.total }},
		{"pricing", func(s sample) time.Duration { return s.pricing }},
		{"end to end", func(s sample) time.Duration { return s.e2e }},
	} {
		p50, p95, p99, mx := pct(m.get)
		fmt.Printf("   %-12s p50 %-10v p95 %-10v p99 %-10v max %v\n", m.label, p50.Round(time.Microsecond), p95.Round(time.Microsecond), p99.Round(time.Microsecond), mx.Round(time.Microsecond))
	}
	for k, v := range errs {
		if !strings.HasPrefix(k, "search_budget") {
			fmt.Printf("   error x%d: %s\n", v, k)
		}
	}
	return res
}
