// Command chaos provides HTTP workload and assertion helpers for the 7 Phase 8
// chaos scenarios orchestrated by harness/chaos/run.sh.
//
// Subcommands:
//
//	load          Run steady quote/redeem/refund load with idempotency retries
//	publish       Create, simulate, and publish a draft (with idempotency retry)
//	lost-response Exercise lost write responses and verify byte-identical retries
//	over-limit    Drive one principal at 10x rate and verify 429 isolation
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: chaos <load|publish|lost-response|over-limit> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "load":
		err = cmdLoad(os.Args[2:])
	case "publish":
		err = cmdPublish(os.Args[2:])
	case "lost-response":
		err = cmdLostResponse(os.Args[2:])
	case "over-limit":
		err = cmdOverLimit(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaos:", err)
		os.Exit(1)
	}
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

type quoteResp struct {
	QuoteID        string `json:"quote_id"`
	RuleVersion    int64  `json:"rule_version"`
	CatalogVersion int64  `json:"catalog_version"`
	Total          int64  `json:"total"`
}

type redeemResp struct {
	Order struct {
		OrderID string `json:"order_id"`
		QuoteID string `json:"quote_id"`
		Total   int64  `json:"total"`
		Units   []struct {
			Line int   `json:"line"`
			Unit int   `json:"unit"`
			Paid int64 `json:"paid"`
		} `json:"units"`
	} `json:"order"`
}

func doJSON(ctx context.Context, client *http.Client, method, url, bearer, customerTok, idemKey string, body []byte) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if customerTok != "" {
		req.Header.Set("X-Customer-Token", customerTok)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func sampleCartBody() []byte {
	return []byte(`{"branch":"B00","channel":"app","lines":[{"sku":"c00-s0","qty":2},{"sku":"c01-s1","qty":1},{"sku":"c02-s2","qty":1}]}`)
}

func cmdLoad(args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	gateway := fs.String("gateway", "http://127.0.0.1:8080", "gateway base URL")
	token := fs.String("token", os.Getenv("P3_SERVICE_TOKEN"), "service bearer token")
	customer := fs.String("customer-token", os.Getenv("P3_CUSTOMER_TOKEN"), "optional customer JWT")
	rate := fs.Int("rate", 50, "requests per second")
	duration := fs.Duration("duration", 15*time.Second, "load duration")
	redeemShare := fs.Int("redeem-pct", 30, "percentage of quotes to redeem")
	refundShare := fs.Int("refund-pct", 0, "percentage of orders to refund")
	retries := fs.Int("retries", 4, "idempotent retries on transient failure")
	maxErrPct := fs.Float64("max-err-pct", 5.0, "maximum allowed unrecovered error percentage")
	branch := fs.String("branch", "B00", "cart branch")
	sku := fs.String("sku", "", "override single-line SKU for cart body")
	fs.Parse(args) //nolint:errcheck

	cartBody := sampleCartBody()
	if *sku != "" {
		cartBody = []byte(fmt.Sprintf(`{"branch":%q,"channel":"app","lines":[{"sku":%q,"qty":2}]}`, *branch, *sku))
	}

	if *token == "" {
		return errors.New("load: -token or P3_SERVICE_TOKEN is required")
	}

	client := &http.Client{Timeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), *duration+15*time.Second)
	defer cancel()

	var okCount, errCount, retryCount atomic.Int64
	var mu sync.Mutex
	seenPairs := make(map[int64]int64) // rule_version -> catalog_version

	ticker := time.NewTicker(time.Second / time.Duration(max(*rate, 1)))
	defer ticker.Stop()
	deadline := time.Now().Add(*duration)
	var wg sync.WaitGroup
	var seq atomic.Int64

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			break
		case <-ticker.C:
		}
		n := seq.Add(1)
		wg.Add(1)
		go func(idx int64) {
			defer wg.Done()
			qKey := newID("chaos-q-")
			var q quoteResp
			var qOK bool
			for attempt := 0; attempt <= *retries; attempt++ {
				if attempt > 0 {
					retryCount.Add(1)
					time.Sleep(150 * time.Millisecond)
				}
				code, raw, err := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes", *token, *customer, qKey, cartBody)
				if err != nil || code == http.StatusBadGateway || code == http.StatusServiceUnavailable {
					continue
				}
				if code == http.StatusCreated || code == http.StatusOK {
					if uErr := json.Unmarshal(raw, &q); uErr == nil && q.QuoteID != "" {
						mu.Lock()
						if prevCat, exists := seenPairs[q.RuleVersion]; exists && prevCat != q.CatalogVersion {
							mu.Unlock()
							errCount.Add(1)
							return
						}
						seenPairs[q.RuleVersion] = q.CatalogVersion
						mu.Unlock()
						qOK = true
						break
					}
				}
				break
			}
			if !qOK {
				errCount.Add(1)
				return
			}
			okCount.Add(1)

			if *redeemShare > 0 && int(idx%100) < *redeemShare {
				rKey := newID("chaos-r-")
				var ord redeemResp
				var rOK bool
				for attempt := 0; attempt <= *retries; attempt++ {
					if attempt > 0 {
						retryCount.Add(1)
						time.Sleep(150 * time.Millisecond)
					}
					code, raw, err := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes/"+q.QuoteID+"/redeem", *token, *customer, rKey, []byte(`{}`))
					if err != nil || code == http.StatusBadGateway || code == http.StatusServiceUnavailable {
						continue
					}
					if code == http.StatusOK || code == http.StatusConflict {
						_ = json.Unmarshal(raw, &ord)
						rOK = true
						break
					}
					break
				}
				if rOK {
					okCount.Add(1)
				} else {
					errCount.Add(1)
				}

				if rOK && ord.Order.OrderID != "" && len(ord.Order.Units) > 0 && *refundShare > 0 && int(idx%100) < *refundShare {
					fKey := newID("chaos-f-")
					body, _ := json.Marshal(map[string]any{
						"units": []map[string]int{{"line": ord.Order.Units[0].Line, "unit": ord.Order.Units[0].Unit}},
					})
					for attempt := 0; attempt <= *retries; attempt++ {
						if attempt > 0 {
							retryCount.Add(1)
							time.Sleep(150 * time.Millisecond)
						}
						code, _, err := doJSON(ctx, client, http.MethodPost, *gateway+"/orders/"+ord.Order.OrderID+"/refunds", *token, "", fKey, body)
						if err != nil || code == http.StatusBadGateway || code == http.StatusServiceUnavailable {
							continue
						}
						if code == http.StatusOK || code == http.StatusConflict {
							okCount.Add(1)
						} else {
							errCount.Add(1)
						}
						break
					}
				}
			}
		}(n)
	}
	wg.Wait()

	ok := okCount.Load()
	errs := errCount.Load()
	tot := ok + errs
	errPct := 0.0
	if tot > 0 {
		errPct = float64(errs) * 100.0 / float64(tot)
	}
	fmt.Printf("chaos load: ok=%d errors=%d retries=%d err_pct=%.2f%% version_pairs=%v\n",
		ok, errs, retryCount.Load(), errPct, seenPairs)
	if errPct > *maxErrPct {
		return fmt.Errorf("error rate %.2f%% exceeded threshold %.2f%%", errPct, *maxErrPct)
	}
	return nil
}

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	gateway := fs.String("gateway", "http://127.0.0.1:8080", "gateway base URL")
	editorToken := fs.String("editor-token", "", "editor SSO/service token")
	pubToken := fs.String("publisher-token", "", "publisher SSO/service token")
	idemKey := fs.String("idempotency-key", newID("chaos-pub-"), "publish idempotency key")
	draftID := fs.String("draft-id", "", "existing draft ID to publish (skip create+simulate if set)")
	expectFail := fs.Bool("expect-fail", false, "expect publish to fail (e.g. mid-prepare kill)")
	ruleDoc := fs.String("rule-doc", `{"schema_version":1,"rules":[{"id":"CHAOS01","name":"chaos promo","availability":{"branches":["B00"]},"pattern":[{"slot":"item","select":{"category":{"in":["c00"]}},"qty":1,"role":"target","pick":"any"}],"benefit":{"type":"percent_off","slot":"item","basis_points":500},"policy":{"priority":1}}]}`, "rules JSON document")
	fs.Parse(args) //nolint:errcheck

	if *pubToken == "" {
		return errors.New("publish: -publisher-token is required")
	}
	client := &http.Client{Timeout: 20 * time.Second}
	ctx := context.Background()

	id := *draftID
	if id == "" {
		if *editorToken == "" {
			return errors.New("publish: -editor-token is required when creating a draft")
		}
		payload := fmt.Sprintf(`{"kind":"rules","document":%s}`, *ruleDoc)
		code, raw, err := doJSON(ctx, client, http.MethodPost, *gateway+"/control/drafts", *editorToken, "", "", []byte(payload))
		if err != nil {
			return fmt.Errorf("create draft: %w", err)
		}
		if code < 200 || code >= 300 {
			return fmt.Errorf("create draft status %d: %s", code, strings.TrimSpace(string(raw)))
		}
		var dr struct {
			DraftID string `json:"draft_id"`
			ID      string `json:"id"`
		}
		_ = json.Unmarshal(raw, &dr)
		id = dr.DraftID
		if id == "" {
			id = dr.ID
		}
		if id == "" {
			return fmt.Errorf("create draft returned no id: %s", string(raw))
		}

		code, raw, err = doJSON(ctx, client, http.MethodPost, *gateway+"/control/drafts/"+id+"/simulate", *editorToken, "", "", []byte(`{}`))
		if err != nil {
			return fmt.Errorf("simulate draft: %w", err)
		}
		if code < 200 || code >= 300 {
			return fmt.Errorf("simulate draft status %d: %s", code, strings.TrimSpace(string(raw)))
		}
		fmt.Printf("draft_id=%s\n", id)
	}

	code, raw, err := doJSON(ctx, client, http.MethodPost, *gateway+"/control/drafts/"+id+"/publish", *pubToken, "", *idemKey, []byte(`{}`))
	if *expectFail {
		if err != nil || code >= 400 {
			fmt.Printf("publish failed as expected (err=%v status=%d)\n", err, code)
			return nil
		}
		return fmt.Errorf("expected publish failure, got status %d: %s", code, string(raw))
	}
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("publish status %d: %s", code, strings.TrimSpace(string(raw)))
	}
	fmt.Printf("publish succeeded: status=%d idem_key=%s body=%s\n", code, *idemKey, strings.TrimSpace(string(raw)))
	return nil
}

func cmdLostResponse(args []string) error {
	fs := flag.NewFlagSet("lost-response", flag.ExitOnError)
	gateway := fs.String("gateway", "http://127.0.0.1:8080", "gateway base URL")
	proxyControl := fs.String("proxy-control", "http://127.0.0.1:18082", "chaos proxy control URL")
	token := fs.String("token", os.Getenv("P3_SERVICE_TOKEN"), "service bearer token")
	customer := fs.String("customer-token", os.Getenv("P3_CUSTOMER_TOKEN"), "optional customer JWT")
	fs.Parse(args) //nolint:errcheck

	if *token == "" {
		return errors.New("lost-response: -token is required")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	ctx := context.Background()

	// 1. Create a quote with proxy in pass-through mode.
	_, _, _ = doJSON(ctx, client, http.MethodPost, *proxyControl+"/drop?enabled=false", "", "", "", nil)
	code, raw, err := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes", *token, *customer, newID("lr-q-"), sampleCartBody())
	if err != nil || (code != http.StatusCreated && code != http.StatusOK) {
		return fmt.Errorf("create quote failed: status=%d err=%v body=%s", code, err, string(raw))
	}
	var q quoteResp
	if err := json.Unmarshal(raw, &q); err != nil || q.QuoteID == "" {
		return fmt.Errorf("decode quote: %w", err)
	}

	// 2. Enable cut-response on the proxy and issue a redeem with a fixed key.
	_, _, err = doJSON(ctx, client, http.MethodPost, *proxyControl+"/drop?enabled=true", "", "", "", nil)
	if err != nil {
		return fmt.Errorf("enable proxy drop: %w", err)
	}
	redeemKey := newID("lr-redeem-")
	code1, _, err1 := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes/"+q.QuoteID+"/redeem", *token, *customer, redeemKey, []byte(`{}`))
	fmt.Printf("first redeem (proxy cut): status=%d err=%v\n", code1, err1)

	// 3. Disable cut-response and retry twice with the same Idempotency-Key.
	_, _, _ = doJSON(ctx, client, http.MethodPost, *proxyControl+"/drop?enabled=false", "", "", "", nil)
	code2, raw2, err2 := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes/"+q.QuoteID+"/redeem", *token, *customer, redeemKey, []byte(`{}`))
	if err2 != nil || code2 != http.StatusOK {
		return fmt.Errorf("retry 1 failed: status=%d err=%v body=%s", code2, err2, string(raw2))
	}
	code3, raw3, err3 := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes/"+q.QuoteID+"/redeem", *token, *customer, redeemKey, []byte(`{}`))
	if err3 != nil || code3 != http.StatusOK {
		return fmt.Errorf("retry 2 failed: status=%d err=%v body=%s", code3, err3, string(raw3))
	}
	if !bytes.Equal(raw2, raw3) {
		return fmt.Errorf("redeem retries were not byte-identical:\n  retry1: %s\n  retry2: %s", string(raw2), string(raw3))
	}
	fmt.Printf("lost-response verified: quote=%s byte-identical retries (%d bytes)\n", q.QuoteID, len(raw2))
	return nil
}

func cmdOverLimit(args []string) error {
	fs := flag.NewFlagSet("over-limit", flag.ExitOnError)
	gateway := fs.String("gateway", "http://127.0.0.1:8080", "gateway base URL")
	noisyToken := fs.String("noisy-token", "", "service token driven at 10x rate")
	quietToken := fs.String("quiet-token", "", "service token kept within normal rate")
	duration := fs.Duration("duration", 10*time.Second, "test duration")
	noisyRate := fs.Int("noisy-rate", 2000, "requests/sec for noisy principal")
	quietRate := fs.Int("quiet-rate", 20, "requests/sec for quiet principal")
	fs.Parse(args) //nolint:errcheck

	if *noisyToken == "" || *quietToken == "" {
		return errors.New("over-limit: -noisy-token and -quiet-token are required")
	}

	client := &http.Client{Timeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), *duration+5*time.Second)
	defer cancel()

	var noisy429, noisyOK, quiet429, quietOK atomic.Int64
	var qMu sync.Mutex
	var quietLatencies []time.Duration

	runWorker := func(token string, rps int, isNoisy bool) {
		interval := time.Second / time.Duration(max(rps, 1))
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		deadline := time.Now().Add(*duration)
		var wg sync.WaitGroup
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case <-ticker.C:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				start := time.Now()
				code, _, err := doJSON(ctx, client, http.MethodPost, *gateway+"/quotes", token, "", newID("ol-"), sampleCartBody())
				d := time.Since(start)
				if err != nil {
					return
				}
				if isNoisy {
					if code == http.StatusTooManyRequests {
						noisy429.Add(1)
					} else if code >= 200 && code < 300 {
						noisyOK.Add(1)
					}
				} else {
					if code == http.StatusTooManyRequests {
						quiet429.Add(1)
					} else if code >= 200 && code < 300 {
						quietOK.Add(1)
						qMu.Lock()
						quietLatencies = append(quietLatencies, d)
						qMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); runWorker(*noisyToken, *noisyRate, true) }()
	go func() { defer wg.Done(); runWorker(*quietToken, *quietRate, false) }()
	wg.Wait()

	p95 := percentile95(quietLatencies)
	fmt.Printf("over-limit: noisy_ok=%d noisy_429=%d quiet_ok=%d quiet_429=%d quiet_p95=%v\n",
		noisyOK.Load(), noisy429.Load(), quietOK.Load(), quiet429.Load(), p95)
	if noisy429.Load() == 0 {
		return errors.New("noisy principal received 0 HTTP 429 responses")
	}
	if quiet429.Load() > 0 {
		return fmt.Errorf("quiet principal received %d HTTP 429 responses", quiet429.Load())
	}
	return nil
}

func percentile95(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	cp := slices.Clone(d)
	slices.Sort(cp)
	idx := (len(cp) * 95) / 100
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}
