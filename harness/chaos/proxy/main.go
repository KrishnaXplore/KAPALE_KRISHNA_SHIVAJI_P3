// Command proxy is a chaos TCP proxy placed between the gateway and a replica.
// In drop/cut-response mode, it forwards the full HTTP request (headers and
// body) to the upstream replica, waits for the replica to begin writing its
// response (confirming the write was processed), and immediately closes the
// client connection to simulate a lost write response.
//
// Usage:
//
//	go run ./harness/chaos/proxy -listen :18081 -upstream replica-1:8081 [-cut-response] [-drop-after N] [-control :18082]
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Status reports the proxy's current configuration and connection counters.
type Status struct {
	CutResponse bool  `json:"cut_response"`
	DropAfter   int64 `json:"drop_after"`
	Connections int64 `json:"connections"`
	Passed      int64 `json:"passed"`
	Cut         int64 `json:"cut"`
}

// Proxy forwards TCP connections to an upstream address and optionally cuts
// connections after forwarding the HTTP request body.
type Proxy struct {
	ListenAddr   string
	UpstreamAddr string
	DialTimeout  time.Duration

	mu          sync.RWMutex
	cutResponse bool
	dropAfter   int64

	connCount atomic.Int64
	passCount atomic.Int64
	cutCount  atomic.Int64

	ln     net.Listener
	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// NewProxy creates a Proxy targeting upstreamAddr.
func NewProxy(listenAddr, upstreamAddr string, cutResponse bool, dropAfter int64) *Proxy {
	return &Proxy{
		ListenAddr:   listenAddr,
		UpstreamAddr: upstreamAddr,
		DialTimeout:  5 * time.Second,
		cutResponse:  cutResponse,
		dropAfter:    dropAfter,
	}
}

// SetCut enables or disables response cutting at runtime.
func (p *Proxy) SetCut(enabled bool) {
	p.mu.Lock()
	p.cutResponse = enabled
	p.mu.Unlock()
}

// SetDropAfter configures the proxy to pass the first n connections and cut
// subsequent ones (0 disables the threshold).
func (p *Proxy) SetDropAfter(n int64) {
	p.mu.Lock()
	p.dropAfter = n
	p.mu.Unlock()
}

// Status returns a snapshot of the proxy's state and counters.
func (p *Proxy) Status() Status {
	p.mu.RLock()
	cut := p.cutResponse
	dropAfter := p.dropAfter
	p.mu.RUnlock()
	return Status{
		CutResponse: cut,
		DropAfter:   dropAfter,
		Connections: p.connCount.Load(),
		Passed:      p.passCount.Load(),
		Cut:         p.cutCount.Load(),
	}
}

func (p *Proxy) shouldCut(connNum int64) bool {
	p.mu.RLock()
	cut := p.cutResponse
	dropAfter := p.dropAfter
	p.mu.RUnlock()
	if dropAfter > 0 {
		return connNum > dropAfter
	}
	return cut
}

// Start binds ListenAddr and begins accepting connections until ctx is canceled.
func (p *Proxy) Start(ctx context.Context) (net.Listener, error) {
	ln, err := net.Listen("tcp", p.ListenAddr)
	if err != nil {
		return nil, err
	}
	p.ln = ln
	loopCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) || loopCtx.Err() != nil {
					return
				}
				continue
			}
			p.wg.Add(1)
			go func(c net.Conn) {
				defer p.wg.Done()
				p.handleConn(loopCtx, c)
			}(conn)
		}
	}()
	return ln, nil
}

// Close stops accepting new connections and waits for active handlers to exit.
func (p *Proxy) Close() error {
	if p.cancel != nil {
		p.cancel()
	}
	var err error
	if p.ln != nil {
		err = p.ln.Close()
	}
	p.wg.Wait()
	return err
}

func (p *Proxy) handleConn(ctx context.Context, clientConn net.Conn) {
	defer clientConn.Close()

	connNum := p.connCount.Add(1)
	dialer := net.Dialer{Timeout: p.DialTimeout}
	upstreamConn, err := dialer.DialContext(ctx, "tcp", p.UpstreamAddr)
	if err != nil {
		return
	}
	defer upstreamConn.Close()

	if !p.shouldCut(connNum) {
		p.passCount.Add(1)
		relayBidirectional(clientConn, upstreamConn)
		return
	}

	p.cutCount.Add(1)
	cutAfterRequest(clientConn, upstreamConn)
}

func relayBidirectional(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	wg.Wait()
}

// cutAfterRequest forwards one HTTP request (including its full body) to
// upstream, waits for upstream to begin writing its response, and then returns
// so the caller closes both sockets without relaying the response.
func cutAfterRequest(clientConn, upstreamConn net.Conn) {
	_ = clientConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(clientConn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	defer req.Body.Close()

	_ = upstreamConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := req.Write(upstreamConn); err != nil {
		return
	}

	// Wait for the upstream to start sending its response so we know the
	// request was received and processed before cutting the client socket.
	_ = upstreamConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var first [1]byte
	_, _ = upstreamConn.Read(first[:])
}

// ControlHandler returns an HTTP handler for runtime mode switching:
//   - GET  /status                   -> JSON Status
//   - POST /drop?enabled=true|false  -> toggle cut_response
//   - POST /drop-after?n=N           -> set drop_after threshold
func (p *Proxy) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Status())
	})
	mux.HandleFunc("POST /drop", func(w http.ResponseWriter, r *http.Request) {
		enabled := true
		if q := r.URL.Query().Get("enabled"); q != "" {
			b, err := strconv.ParseBool(q)
			if err != nil {
				http.Error(w, "invalid enabled boolean", http.StatusBadRequest)
				return
			}
			enabled = b
		}
		p.SetCut(enabled)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Status())
	})
	mux.HandleFunc("POST /drop-after", func(w http.ResponseWriter, r *http.Request) {
		nStr := r.URL.Query().Get("n")
		n, err := strconv.ParseInt(nStr, 10, 64)
		if err != nil || n < 0 {
			http.Error(w, "invalid n", http.StatusBadRequest)
			return
		}
		p.SetDropAfter(n)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Status())
	})
	return mux
}

func main() {
	listenAddr := flag.String("listen", ":18081", "TCP listen address")
	upstreamAddr := flag.String("upstream", "replica-1:8081", "upstream TCP address")
	controlAddr := flag.String("control", "", "optional HTTP control listen address (e.g. :18082)")
	cutResponse := flag.Bool("cut-response", false, "cut connections after forwarding request body")
	dropAfter := flag.Int64("drop-after", 0, "pass N connections, then cut subsequent responses (0 = disabled)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p := NewProxy(*listenAddr, *upstreamAddr, *cutResponse, *dropAfter)
	ln, err := p.Start(ctx)
	if err != nil {
		log.Fatalf("proxy listen %s: %v", *listenAddr, err)
	}
	log.Printf("chaos proxy listening on %s -> %s (cut=%v drop_after=%d)",
		ln.Addr().String(), *upstreamAddr, *cutResponse, *dropAfter)

	var ctrlSrv *http.Server
	if *controlAddr != "" {
		ctrlSrv = &http.Server{Addr: *controlAddr, Handler: p.ControlHandler()}
		go func() {
			if err := ctrlSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("control server error: %v", err)
			}
		}()
		log.Printf("chaos proxy control listening on %s", *controlAddr)
	}

	<-ctx.Done()
	if ctrlSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = ctrlSrv.Shutdown(shutCtx)
		cancel()
	}
	_ = p.Close()
}
