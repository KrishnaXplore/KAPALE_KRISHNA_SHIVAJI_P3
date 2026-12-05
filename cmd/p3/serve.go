package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"p3/harness/generator"
	"p3/internal/checkout"
	"p3/internal/control"
	"p3/internal/gateway"
	"p3/internal/httpapi"
	"p3/internal/observability"
	"p3/internal/postgres"
	"p3/internal/quotes"
)

// hmacKey reads P3_HMAC_KEY ("kid:hex"): the key the gateway signs with.
func hmacKey() (string, []byte, error) { return parseKey("P3_HMAC_KEY", os.Getenv("P3_HMAC_KEY")) }

func parseKey(name, v string) (string, []byte, error) {
	kid, hx, ok := strings.Cut(strings.TrimSpace(v), ":")
	if !ok || kid == "" {
		return "", nil, fmt.Errorf("%s must be kid:hexsecret", name)
	}
	key, err := hex.DecodeString(hx)
	if err != nil || len(key) < 32 {
		return "", nil, fmt.Errorf("%s secret must be ≥ 32 bytes of hex", name)
	}
	return kid, key, nil
}

// replicaKeys reads P3_HMAC_KEYS ("kid:hex,kid:hex"; two during rotation),
// falling back to P3_HMAC_KEY.
func replicaKeys() (httpapi.Keys, error) {
	v := os.Getenv("P3_HMAC_KEYS")
	if v == "" {
		v = os.Getenv("P3_HMAC_KEY")
	}
	keys := httpapi.Keys{}
	for _, part := range strings.Split(v, ",") {
		kid, key, err := parseKey("P3_HMAC_KEYS", part)
		if err != nil {
			return nil, err
		}
		keys[kid] = key
	}
	return keys, nil
}

func serveUntilSignal(addr, adminAddr string, h, adminH http.Handler, draining *atomic.Bool, run func(ctx context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if run != nil {
		if err := run(ctx); err != nil {
			return err
		}
	}
	var adminSrv *http.Server
	if adminAddr != "" && adminAddr != "off" && adminH != nil {
		adminSrv = &http.Server{Addr: adminAddr, Handler: adminH, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("admin server error", "addr", adminAddr, "err", err)
			}
		}()
		slog.Info("admin listening", "addr", adminAddr)
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)
	select {
	case err := <-errc:
		if adminSrv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = adminSrv.Shutdown(sctx)
			cancel()
		}
		return err
	case <-ctx.Done():
	}
	if draining != nil {
		draining.Store(true)
	}
	drainWait := 2 * time.Second
	if v := strings.TrimSpace(os.Getenv("P3_DRAIN_WAIT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			drainWait = d
		}
	}
	if drainWait > 0 {
		slog.Info("draining", "wait", drainWait)
		time.Sleep(drainWait)
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(sctx)
	if adminSrv != nil {
		_ = adminSrv.Shutdown(sctx)
	}
	return err
}

func registerPoolCollector(reg *observability.Registry, db *postgres.DB) {
	reg.RegisterCollector(func() []observability.GaugeSample {
		st := db.Pool.Stat()
		return []observability.GaugeSample{
			{Name: "p3_db_pool_acquired_conns", Help: "Acquired DB pool connections", Value: float64(st.AcquiredConns())},
			{Name: "p3_db_pool_idle_conns", Help: "Idle DB pool connections", Value: float64(st.IdleConns())},
			{Name: "p3_db_pool_total_conns", Help: "Total DB pool connections", Value: float64(st.TotalConns())},
			{Name: "p3_db_pool_acquire_wait_seconds", Help: "Cumulative DB pool acquire wait seconds", Value: st.AcquireDuration().Seconds()},
		}
	})
}

func parseRateLimit(envName, def string) (gateway.Limit, error) {
	v := envOr(envName, def)
	rStr, bStr, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok {
		return gateway.Limit{}, fmt.Errorf("%s must be rate/burst (got %q)", envName, v)
	}
	rate, err := strconv.ParseFloat(strings.TrimSpace(rStr), 64)
	if err != nil || rate <= 0 {
		return gateway.Limit{}, fmt.Errorf("%s invalid rate in %q", envName, v)
	}
	burst, err := strconv.ParseFloat(strings.TrimSpace(bStr), 64)
	if err != nil || burst <= 0 {
		return gateway.Limit{}, fmt.Errorf("%s invalid burst in %q", envName, v)
	}
	return gateway.Limit{Rate: rate, Burst: burst}, nil
}

// Corpus is the benchmark corpus every simulation includes: n carts each
// of the representative and adversarial generator specs.
func Corpus(n int) []quotes.SimCart {
	out := make([]quotes.SimCart, 0, 2*n)
	for _, spec := range []generator.PricingSpec{generator.PricingRepresentative, generator.PricingAdversarial} {
		for i := 0; i < n; i++ {
			in := generator.PricingInput(spec, uint64(i+1))
			out = append(out, quotes.SimCart{Lines: in.Lines, Branch: in.Branch, Channel: in.Channel, At: in.At, Location: in.Location})
		}
	}
	return out
}

func replica(args []string) error {
	observability.InitLogger(os.Stdout)
	reg := observability.NewRegistry(observability.Enabled())
	fs := flag.NewFlagSet("replica", flag.ExitOnError)
	url := fs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL URL")
	addr := fs.String("addr", envOr("P3_ADDR", ":8081"), "listen address")
	adminAddr := fs.String("admin-addr", envOr("P3_ADMIN_ADDR", ":9090"), "admin listen address")
	conns := fs.Int("max-conns", 32, "connection pool size")
	corpusN := fs.Int("corpus", 200, "benchmark carts per generator spec per simulation")
	fs.Parse(args) //nolint:errcheck
	keys, err := replicaKeys()
	if err != nil {
		return err
	}
	ctx := context.Background()
	db, err := postgres.Open(ctx, *url, int32(*conns))
	if err != nil {
		return err
	}
	defer db.Close()
	store := quotes.NewStore(db, 0)
	facts := &quotes.FactsCache{DB: db}
	qs := &quotes.Service{DB: db, Store: store, Facts: facts, Revocations: quotes.DBRevocations{DB: db}}
	registerPoolCollector(reg, db)
	reg.RegisterCollector(func() []observability.GaugeSample {
		fs := facts.Stats()
		ready := 0.0
		if fs.Ready {
			ready = 1.0
		}
		out := []observability.GaugeSample{
			{Name: "p3_facts_ready", Help: "Facts cache ready (1=ready, 0=not)", Value: ready},
			{Name: "p3_facts_entries", Help: "Facts cache entries", Value: float64(fs.Entries)},
			{Name: "p3_facts_corrections_total", Help: "Facts cache reconciliation corrections", Value: float64(fs.Corrections)},
			{Name: "p3_facts_dropped_total", Help: "Facts cache dropped notifications", Value: float64(fs.Dropped)},
		}
		if len(fs.NotifyLag) > 0 {
			out = append(out, observability.GaugeSample{Name: "p3_facts_notify_lag_seconds", Help: "Latest facts notify lag seconds", Value: fs.NotifyLag[len(fs.NotifyLag)-1].Seconds()})
		}
		if len(fs.SnapshotAge) > 0 {
			out = append(out, observability.GaugeSample{Name: "p3_facts_snapshot_age_seconds", Help: "Latest facts snapshot age seconds", Value: fs.SnapshotAge[len(fs.SnapshotAge)-1].Seconds()})
		}
		ss := store.Stats()
		out = append(out,
			observability.GaugeSample{Name: "p3_store_active_hits_total", Help: "Version store active hits", Value: float64(ss.ActiveHits)},
			observability.GaugeSample{Name: "p3_store_cache_hits_total", Help: "Version store LRU cache hits", Value: float64(ss.CacheHits)},
			observability.GaugeSample{Name: "p3_store_loads_total", Help: "Version store DB loads", Value: float64(ss.Loads)},
			observability.GaugeSample{Name: "p3_store_coalesced_total", Help: "Version store coalesced loads", Value: float64(ss.Coalesced)},
			observability.GaugeSample{Name: "p3_store_peak_rules", Help: "Version store peak resident rule versions", Value: float64(ss.PeakRules)},
			observability.GaugeSample{Name: "p3_store_peak_catalogs", Help: "Version store peak resident catalog versions", Value: float64(ss.PeakCatalogs)},
		)
		return out
	})
	var draining atomic.Bool
	srv := &httpapi.Server{Keys: keys, DB: db, Quotes: qs, Facts: facts,
		Obs:      reg,
		Draining: &draining,
		Checkout: &checkout.Service{DB: db, Quotes: qs},
		Control:  &control.Service{DB: db, Quotes: qs, Corpus: Corpus(*corpusN)}}
	return serveUntilSignal(*addr, *adminAddr, srv.Handler(), observability.AdminHandler(reg), &draining, func(ctx context.Context) error {
		if err := facts.Start(ctx); err != nil {
			return err
		}
		if _, err := store.Refresh(ctx); err != nil && !errors.Is(err, postgres.ErrNoActive) {
			return err
		}
		go func() { // follow the active pointer (readiness; quotes load stamped versions by id)
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if _, err := store.Refresh(ctx); err != nil && !errors.Is(err, postgres.ErrNoActive) && ctx.Err() == nil {
						slog.Warn("version refresh failed", "err", err)
					}
				}
			}
		}()
		return nil
	})
}

func gatewayCmd(args []string) error {
	observability.InitLogger(os.Stdout)
	reg := observability.NewRegistry(observability.Enabled())
	fs := flag.NewFlagSet("gateway", flag.ExitOnError)
	url := fs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL URL")
	addr := fs.String("addr", envOr("P3_ADDR", ":8080"), "listen address")
	adminAddr := fs.String("admin-addr", envOr("P3_ADMIN_ADDR", ":9090"), "admin listen address")
	replicas := fs.String("replicas", os.Getenv("P3_REPLICAS"), "comma-separated replica base URLs")
	ssoJWKS := fs.String("sso-jwks", os.Getenv("P3_SSO_JWKS"), "SSO JWKS file or URL")
	custJWKS := fs.String("customer-jwks", os.Getenv("P3_CUSTOMER_JWKS"), "customer-token JWKS file or URL")
	fourEyes := fs.Bool("four-eyes", os.Getenv("P3_FOUR_EYES") != "false", "publisher must not have edited the draft")
	fs.Parse(args) //nolint:errcheck
	kid, key, err := hmacKey()
	if err != nil {
		return err
	}
	if *replicas == "" {
		return errors.New("gateway: no replicas (-replicas or P3_REPLICAS)")
	}
	svcLim, err := parseRateLimit("P3_RATE_SERVICE", "200/400")
	if err != nil {
		return err
	}
	usrLim, err := parseRateLimit("P3_RATE_USER", "20/40")
	if err != nil {
		return err
	}
	ctx := context.Background()
	db, err := postgres.Open(ctx, *url, 8)
	if err != nil {
		return err
	}
	defer db.Close()
	registerPoolCollector(reg, db)
	var draining atomic.Bool
	g := &gateway.Gateway{
		DB: db, Creds: &gateway.Credentials{DB: db}, Replicas: strings.Split(*replicas, ","),
		Kid: kid, Key: key, FourEyes: *fourEyes,
		Obs: reg, Draining: &draining,
	}
	g.Limits.Service = svcLim
	g.Limits.User = usrLim
	if *ssoJWKS != "" {
		g.SSO = &gateway.Verifier{Issuer: envOr("P3_SSO_ISSUER", "p3-sso"), Audience: envOr("P3_SSO_AUDIENCE", "p3"), Keys: &gateway.JWKS{Source: *ssoJWKS}}
	}
	if *custJWKS != "" {
		g.Customer = &gateway.Verifier{Issuer: envOr("P3_CUSTOMER_ISSUER", "p3-customers"), Audience: envOr("P3_CUSTOMER_AUDIENCE", "p3"), Keys: &gateway.JWKS{Source: *custJWKS}}
	}
	return serveUntilSignal(*addr, *adminAddr, g.Handler(), observability.AdminHandler(reg), &draining, func(ctx context.Context) error {
		if err := g.Creds.Start(ctx); err != nil {
			return err
		}
		return g.Start(ctx)
	})
}

// credentials issues a service credential directly in the database
// (bootstrap: the first admin credential cannot come through the API).
func credentials(args []string) error {
	if len(args) == 0 || args[0] != "issue" {
		return errors.New("usage: p3 credentials issue --service NAME --scope role:… [--scope …] [--expires 720h]")
	}
	fs := flag.NewFlagSet("credentials issue", flag.ExitOnError)
	url := fs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL URL")
	service := fs.String("service", "", "service name (identity svc:NAME)")
	ttl := fs.Duration("expires", 30*24*time.Hour, "lifetime (≤ 2160h = 90 days)")
	var scopes multi
	fs.Var(&scopes, "scope", "scope (repeatable): role:…, branch:…, channel:…")
	fs.Parse(args[1:]) //nolint:errcheck
	if *service == "" {
		return errors.New("credentials: -service is required")
	}
	ctx := context.Background()
	db, err := postgres.Open(ctx, *url, 2)
	if err != nil {
		return err
	}
	defer db.Close()
	c, err := control.IssueCredential(ctx, db, *service, scopes, *ttl, "system:cli")
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "credential %s (kid %s) for svc:%s, expires %s\n", c.CredentialID, c.Kid, c.Service, c.ExpiresAt.UTC().Format(time.RFC3339))
	fmt.Println(c.Token) // shown once
	return nil
}

// token is a development and test issuer (never for production):
//
//	p3 token keygen --out DIR [--kid dev1]      Ed25519 key + jwks.json
//	p3 token --kind sso|customer --sub S [--roles a,b] [--key FILE] [--ttl 1h]
//
// The gateway trusts these tokens only when the key's JWKS is configured.
func token(args []string) error {
	if len(args) > 0 && args[0] == "keygen" {
		fs := flag.NewFlagSet("token keygen", flag.ExitOnError)
		out := fs.String("out", ".", "directory")
		kid := fs.String("kid", "dev1", "key ID")
		fs.Parse(args[1:]) //nolint:errcheck
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if err := os.WriteFile(*out+"/"+*kid+".key", []byte(*kid+":"+hex.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
			return err
		}
		return os.WriteFile(*out+"/jwks.json", gateway.JWKSFor(map[string]ed25519.PublicKey{*kid: pub}), 0o644)
	}
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	kind := fs.String("kind", "", "sso | customer")
	keyFile := fs.String("key", envOr("P3_TOKEN_KEY", "dev1.key"), "key file from `p3 token keygen`")
	sub := fs.String("sub", "", "subject (user or customer ID)")
	roles := fs.String("roles", "", "comma-separated roles (sso)")
	ttl := fs.Duration("ttl", time.Hour, "lifetime")
	fs.Parse(args) //nolint:errcheck
	iss, aud := envOr("P3_SSO_ISSUER", "p3-sso"), envOr("P3_SSO_AUDIENCE", "p3")
	switch *kind {
	case "sso":
	case "customer":
		iss, aud = envOr("P3_CUSTOMER_ISSUER", "p3-customers"), envOr("P3_CUSTOMER_AUDIENCE", "p3")
		if *roles != "" {
			return errors.New("token: customer tokens carry no roles")
		}
	default:
		return errors.New("token: --kind sso|customer is required")
	}
	if *sub == "" {
		return errors.New("token: --sub is required")
	}
	raw, err := os.ReadFile(*keyFile)
	if err != nil {
		return err
	}
	kid, hx, _ := strings.Cut(strings.TrimSpace(string(raw)), ":")
	seed, err := hex.DecodeString(hx)
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("token: bad key file")
	}
	c := gateway.Claims{Iss: iss, Sub: *sub, Aud: []string{aud}}
	if *roles != "" {
		c.Roles = strings.Split(*roles, ",")
	}
	now := time.Now()
	c.Iat, c.Exp = now.Unix(), now.Add(*ttl).Unix()
	fmt.Println(gateway.Mint(ed25519.NewKeyFromSeed(seed), kid, c))
	return nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
