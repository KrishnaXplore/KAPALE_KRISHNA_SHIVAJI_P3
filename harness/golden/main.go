// Command golden runs a pack of golden carts (either the built-in 40 carts in
// internal/pricing/testdata/golden or an external -pack DIR) through POST /quotes
// on the gateway and reports pass/fail per cart.
//
//	go run ./harness/golden -gateway URL -token TOKEN [-pack DIR]
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const builtinGoldenDir = "internal/pricing/testdata/golden"

type cartFile struct {
	Why     string    `json:"why"`
	Branch  string    `json:"branch"`
	Channel string    `json:"channel"`
	Lines   []lineReq `json:"lines"`
	Cart    [][]any   `json:"cart"`
	Total   *int64    `json:"total"`
}

type lineReq struct {
	SKU string `json:"sku"`
	Qty int    `json:"qty"`
}

type quoteReq struct {
	Branch  string    `json:"branch"`
	Channel string    `json:"channel"`
	Lines   []lineReq `json:"lines"`
}

type quoteResp struct {
	QuoteID       string `json:"quote_id"`
	Gross         int64  `json:"gross"`
	ItemDiscount  int64  `json:"item_discount"`
	OrderDiscount int64  `json:"order_discount"`
	Total         int64  `json:"total"`
	Lines         []struct {
		Line      int   `json:"line"`
		Qty       int   `json:"qty"`
		UnitPrice int64 `json:"unit_price"`
		Discount  int64 `json:"discount"`
		Paid      int64 `json:"paid"`
	} `json:"lines"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type cartResult struct {
	Name   string
	Passed bool
	Total  int64
	Err    string
}

func main() {
	gateway := flag.String("gateway", "", "gateway base URL (e.g. http://localhost:8080)")
	token := flag.String("token", "", "bearer token for POST /quotes")
	pack := flag.String("pack", "", "optional external golden pack directory")
	branch := flag.String("branch", "B1", "default branch when cart omits branch")
	channel := flag.String("channel", "app", "default channel when cart omits channel")
	timeout := flag.Duration("timeout", 15*time.Second, "HTTP request timeout")
	flag.Parse()

	if *pack == "" {
		fmt.Println("official pack: not supplied")
		if *gateway == "" {
			return
		}
	}
	if *gateway == "" {
		fmt.Fprintln(os.Stderr, "golden: -gateway is required when -pack is set")
		os.Exit(2)
	}

	dir := *pack
	if dir == "" {
		dir = builtinGoldenDir
	}

	client := &http.Client{Timeout: *timeout}
	results, err := runPack(client, strings.TrimRight(*gateway, "/"), *token, dir, *branch, *channel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "golden: %v\n", err)
		os.Exit(1)
	}

	passed := 0
	for _, r := range results {
		if r.Passed {
			passed++
			fmt.Printf("PASS %s (total=%d)\n", r.Name, r.Total)
		} else {
			fmt.Printf("FAIL %s: %s\n", r.Name, r.Err)
		}
	}
	fmt.Printf("golden: %d/%d passed\n", passed, len(results))
	if passed != len(results) {
		os.Exit(1)
	}
}

func runPack(client *http.Client, gateway, token, dir, defBranch, defChannel string) ([]cartResult, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("no *.json carts found in %s", dir)
	}

	runID := time.Now().UTC().Format("20060102T150405.000000000")
	results := make([]cartResult, 0, len(files))
	for i, path := range files {
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		res := runOneCart(client, gateway, token, path, name, defBranch, defChannel, fmt.Sprintf("golden-%s-%d", runID, i))
		results = append(results, res)
	}
	return results, nil
}

func runOneCart(client *http.Client, gateway, token, path, name, defBranch, defChannel, reqID string) cartResult {
	raw, err := os.ReadFile(path)
	if err != nil {
		return cartResult{Name: name, Err: err.Error()}
	}
	var cf cartFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return cartResult{Name: name, Err: fmt.Sprintf("decode cart: %v", err)}
	}
	lines := cf.Lines
	if len(lines) == 0 && len(cf.Cart) > 0 {
		for _, c := range cf.Cart {
			if len(c) < 4 {
				return cartResult{Name: name, Err: "invalid cart tuple"}
			}
			sku, _ := c[0].(string)
			qtyF, _ := c[3].(float64)
			lines = append(lines, lineReq{SKU: sku, Qty: int(qtyF)})
		}
	}
	if len(lines) == 0 {
		return cartResult{Name: name, Err: "empty lines"}
	}
	branch := cf.Branch
	if branch == "" {
		branch = defBranch
	}
	channel := cf.Channel
	if channel == "" {
		channel = defChannel
	}

	body, err := json.Marshal(quoteReq{Branch: branch, Channel: channel, Lines: lines})
	if err != nil {
		return cartResult{Name: name, Err: err.Error()}
	}
	req, err := http.NewRequest(http.MethodPost, gateway+"/quotes", bytes.NewReader(body))
	if err != nil {
		return cartResult{Name: name, Err: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Request-Id", reqID)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return cartResult{Name: name, Err: fmt.Sprintf("POST /quotes: %v", err)}
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return cartResult{Name: name, Err: fmt.Sprintf("read response: %v", err)}
	}

	var qr quoteResp
	if err := json.Unmarshal(respBytes, &qr); err != nil {
		return cartResult{Name: name, Err: fmt.Sprintf("HTTP %d, invalid JSON: %v", resp.StatusCode, err)}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return cartResult{Name: name, Err: fmt.Sprintf("HTTP %d (%s: %s)", resp.StatusCode, qr.Code, qr.Message)}
	}

	if qr.Gross-qr.ItemDiscount-qr.OrderDiscount != qr.Total || qr.Total < 0 {
		return cartResult{Name: name, Err: fmt.Sprintf("money mismatch: gross=%d item=%d order=%d total=%d",
			qr.Gross, qr.ItemDiscount, qr.OrderDiscount, qr.Total)}
	}
	var linePaidSum int64
	for _, l := range qr.Lines {
		linePaidSum += l.Paid
	}
	if len(qr.Lines) > 0 && linePaidSum != qr.Total {
		return cartResult{Name: name, Err: fmt.Sprintf("lines paid sum %d != total %d", linePaidSum, qr.Total)}
	}
	if cf.Total != nil && qr.Total != *cf.Total {
		return cartResult{Name: name, Total: qr.Total, Err: fmt.Sprintf("total=%d, want %d", qr.Total, *cf.Total)}
	}
	return cartResult{Name: name, Passed: true, Total: qr.Total}
}
