package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func upstreamAddr(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}
	return u.Host
}

func TestProxyNormalAndCutResponse(t *testing.T) {
	var upstreamHits atomic.Int64
	var lastBody atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		lastBody.Store(string(b))
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"order":{"order_id":"ord_1"}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := NewProxy("127.0.0.1:0", upstreamAddr(t, srv), false, 0)
	ln, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	defer p.Close()

	// Use DisableKeepAlives so each HTTP request opens a fresh TCP connection
	// to test per-connection proxy behavior deterministically.
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	proxyURL := "http://" + ln.Addr().String() + "/quotes/q_1/redeem"

	// 1. Normal proxying succeeds and returns full upstream response.
	resp, err := client.Post(proxyURL, "application/json", strings.NewReader(`{"ok":true}`))
	if err != nil {
		t.Fatalf("normal request failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read normal response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != `{"order":{"order_id":"ord_1"}}` {
		t.Fatalf("unexpected normal response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", got)
	}

	// 2. Enable cut-response mode: upstream receives full request body and
	// processes the write, while client sees a dropped connection.
	p.SetCut(true)
	resp, err = client.Post(proxyURL, "application/json", strings.NewReader(`{"write":"commit-me"}`))
	if err == nil {
		resp.Body.Close()
		t.Fatalf("expected connection drop error in cut-response mode, got status %d", resp.StatusCode)
	}
	if got := upstreamHits.Load(); got != 2 {
		t.Fatalf("expected upstream to process write (hits=2), got %d", got)
	}
	if gotBody, _ := lastBody.Load().(string); gotBody != `{"write":"commit-me"}` {
		t.Fatalf("upstream did not receive full request body, got %q", gotBody)
	}

	st := p.Status()
	if st.Passed != 1 || st.Cut != 1 {
		t.Fatalf("unexpected status counters: %+v", st)
	}
}

func TestProxyDropAfterAndControlAPI(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := NewProxy("127.0.0.1:0", upstreamAddr(t, srv), false, 2)
	ln, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	defer p.Close()

	ctrlSrv := httptest.NewServer(p.ControlHandler())
	defer ctrlSrv.Close()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	proxyURL := "http://" + ln.Addr().String() + "/test"

	// First 2 connections pass.
	for i := 1; i <= 2; i++ {
		resp, err := client.Post(proxyURL, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status=%d", i, resp.StatusCode)
		}
	}

	// 3rd connection is cut.
	if resp, err := client.Post(proxyURL, "application/json", strings.NewReader(`{}`)); err == nil {
		resp.Body.Close()
		t.Fatalf("expected 3rd request to be cut")
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 upstream hits, got %d", hits.Load())
	}

	// Reset drop-after via control endpoint and verify traffic passes again.
	res, err := client.Post(ctrlSrv.URL+"/drop-after?n=0", "application/json", nil)
	if err != nil {
		t.Fatalf("control drop-after failed: %v", err)
	}
	var st Status
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	res.Body.Close()
	if st.DropAfter != 0 {
		t.Fatalf("expected drop_after=0, got %d", st.DropAfter)
	}

	resp, err := client.Post(proxyURL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("request after reset failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after reset, got %d", resp.StatusCode)
	}
}
