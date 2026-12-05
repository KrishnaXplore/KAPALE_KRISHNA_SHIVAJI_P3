package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunPackMockGateway(t *testing.T) {
	dir := t.TempDir()
	cart1 := `{"branch":"B1","channel":"app","lines":[{"sku":"a1","qty":2}],"total":1800}`
	cart2 := `{"cart":[["b1","b",500,1]],"total":500}`
	if err := os.WriteFile(filepath.Join(dir, "c1.json"), []byte(cart1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c2.json"), []byte(cart2), 0644); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/quotes" || r.Method != http.MethodPost {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil))}, nil
			}
			if r.Header.Get("Authorization") != "Bearer tok" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(bytes.NewBufferString(`{"code":"unauthorized"}`))}, nil
			}
			var req quoteReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(bytes.NewBufferString(err.Error()))}, nil
			}
			var resp quoteResp
			if req.Lines[0].SKU == "a1" {
				resp = quoteResp{
					QuoteID: "q_01", Gross: 2000, ItemDiscount: 200, Total: 1800,
					Lines: []struct {
						Line      int   `json:"line"`
						Qty       int   `json:"qty"`
						UnitPrice int64 `json:"unit_price"`
						Discount  int64 `json:"discount"`
						Paid      int64 `json:"paid"`
					}{{Line: 0, Qty: 2, UnitPrice: 1000, Discount: 200, Paid: 1800}},
				}
			} else {
				resp = quoteResp{
					QuoteID: "q_02", Gross: 500, Total: 500,
					Lines: []struct {
						Line      int   `json:"line"`
						Qty       int   `json:"qty"`
						UnitPrice int64 `json:"unit_price"`
						Discount  int64 `json:"discount"`
						Paid      int64 `json:"paid"`
					}{{Line: 0, Qty: 1, UnitPrice: 500, Paid: 500}},
				}
			}
			b, _ := json.Marshal(resp)
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(b)),
			}, nil
		}),
	}

	results, err := runPack(client, "http://mock.local", "tok", dir, "B1", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	for _, r := range results {
		if !r.Passed {
			t.Errorf("%s failed: %s", r.Name, r.Err)
		}
	}

	// Verify failure on wrong total.
	if err := os.WriteFile(filepath.Join(dir, "c3.json"), []byte(`{"lines":[{"sku":"a1","qty":1}],"total":999}`), 0644); err != nil {
		t.Fatal(err)
	}
	results, err = runPack(client, "http://mock.local", "tok", dir, "B1", "app")
	if err != nil {
		t.Fatal(err)
	}
	if results[2].Passed {
		t.Errorf("expected c3 to fail total check, got pass")
	}
}

func TestBuiltinGoldenCount(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", builtinGoldenDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 40 {
		t.Fatalf("built-in golden count = %d, want 40", len(files))
	}
}
