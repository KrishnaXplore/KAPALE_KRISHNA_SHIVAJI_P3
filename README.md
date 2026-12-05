# P3 · Promotion and Pricing Engine

## Problem Statement

### What to Build
- Apply **JSON promotion rules** to find the **lowest valid cart price**.
- Enforce **item-use** and **promotion exclusivity** constraints.
- **Explain** which rules won and each pricing decision.
- **Split discounts exactly** across cart lines (so line discounts always sum to the total discount).
- **Version the rules** atomically for **quote replay**.
- Enforce **once-per-30-days customer redemption** limits across replicas.

### What to Prove
- Pass **40 golden carts**, including **8 where greedy fails**.
- Show **deterministic quotes** and **exact discount totals**.
- Target **p95 under 50 ms** with **500 active rules** at **200 requests per second**.

---

## Architecture

- **Single binary (`cmd/p3`)**: one Go binary (`p3`) with subcommands `gateway`, `replica`, `migrate`, `credentials`, `token`, and `healthcheck`.
- **Pure pricing core (`internal/rules`, `internal/pricing`)**: no HTTP, no SQL, no clock, no randomness. `internal/rules` decodes schema v1 JSON, validates and classifies conditions into 3 stages, canonicalizes with RFC 8785, and builds an inverted candidate index. `internal/pricing` runs exact branch-and-bound (`search_version = 3`, with unit classes and component decomposition), enforces the central compatibility policy, settles integer largest-remainder allocations, and produces a canonical SHA-256 trace.
- **Gateway & replicas (`internal/gateway`, `internal/httpapi`)**: the gateway authenticates callers (service bearer tokens `p3s_...`, EdDSA customer/SSO JWTs), enforces per-principal token-bucket rate limits, stamps admitted quotes with immutable `(rule_version, catalog_version, semantics_version, search_version, evaluated_at, work_budget)`, and routes HMAC-signed (`P3-Signature`) requests to replicas. Replicas keep compiled rules, catalogs, and a `LISTEN`/`NOTIFY`-backed customer facts cache in memory.
- **Persistence (`internal/postgres`, `migrations/`)**: PostgreSQL 16 via `pgx/v5` (no ORM), with immutable rule/catalog versions, monotonic `active_pointer` epochs, `quotes`, `orders`, `redemption_events`, `refunds`, `operations`, `drafts`, `simulations`, `credentials`, and `audit_log`.
- **Observability (`internal/observability`)**: structured `slog` JSON logs, signed `P3-Traceparent` propagation, and Prometheus `/metrics` plus `/debug/pprof/*` on the admin port (`P3_ADMIN_ADDR`, default `:9090`).

See [DESIGN.md](DESIGN.md) for the full architecture and [docs/PHASES.md](docs/PHASES.md) for the build plan.

---

## How to Run

### 1. Start the Compose stack

```zsh
./scripts/dev-secrets.sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o .bin/p3 ./cmd/p3
docker compose up -d --build --wait
./scripts/seed-demo.sh
```

> Adjust `GOARCH` to `amd64` on x86_64 hosts. `dev-secrets.sh` generates git-ignored local secrets in `.env` and `.secrets/`; `seed-demo.sh` bootstraps an admin credential, issues a service token to `.secrets/service.token`, and publishes a demo rule set and catalog.

### 2. Quote, redeem, and refund (`curl`)

```zsh
TOK=$(cat .secrets/service.token)

# Quote
QUOTE=$(curl -fsS -X POST http://127.0.0.1:8080/quotes \
  -H "Authorization: Bearer $TOK" -H "Content-Type: application/json" \
  -d '{"branch":"B04","channel":"app","lines":[{"sku":"shirt-blue","qty":2}]}')
QUOTE_ID=$(printf '%s' "$QUOTE" | python3 -c 'import sys,json; print(json.load(sys.stdin)["quote_id"])')

# Redeem
ORDER=$(curl -fsS -X POST "http://127.0.0.1:8080/quotes/$QUOTE_ID/redeem" \
  -H "Authorization: Bearer $TOK" -H "Idempotency-Key: redeem-demo-1" \
  -H "Content-Type: application/json" -d '{}')
ORDER_ID=$(printf '%s' "$ORDER" | python3 -c 'import sys,json; print(json.load(sys.stdin)["order"]["order_id"])')

# Refund unit 0 of line 0
curl -fsS -X POST "http://127.0.0.1:8080/orders/$ORDER_ID/refunds" \
  -H "Authorization: Bearer $TOK" -H "Idempotency-Key: refund-demo-1" \
  -H "Content-Type: application/json" \
  -d '{"units":[{"line":0,"unit":0}]}'
```

### 3. Publish a draft (four-eyes workflow)

```zsh
EDITOR_JWT=$(P3_SSO_ISSUER=p3-demo P3_SSO_AUDIENCE=p3-control \
  go run ./cmd/p3 token --kind sso --key .secrets/demo1.key --sub editor1 --roles marketing.editor)
PUB_JWT=$(P3_SSO_ISSUER=p3-demo P3_SSO_AUDIENCE=p3-control \
  go run ./cmd/p3 token --kind sso --key .secrets/demo1.key --sub publisher1 --roles marketing.publisher)

DRAFT_ID=$(python3 -c 'import sys,json; print(json.dumps({"kind":"rules","document":json.load(open(sys.argv[1]))}))' \
  internal/rules/testdata/spend-x-get-gift.json \
  | curl -fsS -X POST http://127.0.0.1:8080/control/drafts \
    -H "Authorization: Bearer $EDITOR_JWT" -H "Content-Type: application/json" -d @- \
  | python3 -c 'import sys,json; print(json.load(sys.stdin)["draft_id"])')

curl -fsS -X POST "http://127.0.0.1:8080/control/drafts/$DRAFT_ID/validate" \
  -H "Authorization: Bearer $EDITOR_JWT"
curl -fsS -X POST "http://127.0.0.1:8080/control/drafts/$DRAFT_ID/simulate" \
  -H "Authorization: Bearer $EDITOR_JWT" -H "Content-Type: application/json" -d '{}'
curl -fsS -X POST "http://127.0.0.1:8080/control/drafts/$DRAFT_ID/publish" \
  -H "Authorization: Bearer $PUB_JWT" -H "Idempotency-Key: pub-demo-1"
```

---

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | — | PostgreSQL 16 connection string |
| `P3_ADDR` | `:8080` (gateway) / `:8081` (replica) | Public/internal HTTP listen address |
| `P3_ADMIN_ADDR` | `:9090` | Admin HTTP listen address (`/metrics`, `/debug/pprof/*`; `"off"` disables) |
| `P3_REPLICAS` | — | Comma-separated replica base URLs (gateway) |
| `P3_HMAC_KEY` | — | Gateway → replica signing key (`kid:hexsecret`, ≥ 32 bytes) |
| `P3_HMAC_KEYS` | falls back to `P3_HMAC_KEY` | Replica accepted HMAC keys (`kid:hex,kid:hex` for rotation) |
| `P3_SSO_JWKS` | — | Marketing SSO EdDSA JWKS file path or URL |
| `P3_SSO_ISSUER` | `p3-sso` (Compose: `p3-demo`) | Expected `iss` for marketing SSO JWTs |
| `P3_SSO_AUDIENCE` | `p3` (Compose: `p3-control`) | Expected `aud` for marketing SSO JWTs |
| `P3_CUSTOMER_JWKS` | — | Customer EdDSA JWKS file path or URL |
| `P3_CUSTOMER_ISSUER` | `p3-customers` (Compose: `p3-demo`) | Expected `iss` for customer JWTs |
| `P3_CUSTOMER_AUDIENCE` | `p3` (Compose: `p3-checkout`) | Expected `aud` for customer JWTs |
| `P3_FOUR_EYES` | `on` | Require publisher ≠ draft editors (`false` disables check) |
| `P3_RATE_SERVICE` | `200/400` | Service principal rate limit (`rate/burst` req/s) |
| `P3_RATE_USER` | `20/40` | User principal rate limit (`rate/burst` req/s) |
| `P3_DRAIN_WAIT` | `2s` | Graceful shutdown drain wait before `http.Server.Shutdown` |
| `P3_LOG_LEVEL` | `info` | `slog` level (`debug`, `info`, `warn`, `error`) |
| `P3_OBSERVABILITY` | `on` | Enable per-stage metrics, structured logs, and tracing (`on`/`off`) |

---

## Measured Results

See [docs/benchmarks/load.md](docs/benchmarks/load.md) and [docs/benchmarks/benchmarks.md](docs/benchmarks/benchmarks.md):

| Check | Target | Achieved | Evidence |
|---|---|---|---|
| End-to-end quote load (200 req/s, 500 rules, 30 lines) | p95 < 50 ms | p95 8.70–9.74 ms (write-total p95 3.33–3.58 ms) | [quoteload-final.txt](docs/results/phase-6/quoteload-final.txt) |
| Simulation isolation (6 × 10,400-cart sims) | ≤ +10% e2e p95 | p95 9.24–9.44 ms (−3.1%) | [quoteload-final.txt](docs/results/phase-6/quoteload-final.txt) |
| API & gateway overhead (200 req/s, 2 replicas) | < 2 ms API; < 1 ms gw | API p95 0.30 ms (30L); gw p95 −54 µs; 429 p95 112 µs | [api.txt](docs/results/phase-6/api.txt) |
| Observability overhead (`on` vs `off`) | < 0.2 ms p95 | 30L p95 167.6 µs vs 188.5 µs; `Observe` 4.302 ns/op, 0 allocs | [obs-on.txt](docs/results/phase-7/obs-on.txt), [obs-off.txt](docs/results/phase-7/obs-off.txt) |
| Golden carts & greedy traps | 40/40 (8 greedy traps) | 40/40 pass, 8 proven greedy traps | `internal/pricing/testdata/golden/` |
| PITR backup & restore drill | RPO ≤ 5 min, RTO ≤ 30 min | RPO = 0 rows (265/265), RTO = 1.12 s | [restore.txt](docs/results/phase-7/restore.txt) |
| SIGTERM drain & kill-replica (180 req/s) | 0 failed requests | 1,800/1,800 ok (drain), 2,158/2,158 ok (kill), 0% errors | [sigterm-drain.txt](docs/results/phase-7/sigterm-drain.txt), [gateway-kill-replica.txt](docs/results/phase-8/gateway-kill-replica.txt) |

---

## Known Limits & Next Steps

- **Dense/adversarial search budget**: carts with heavy rule overlap that exceed 200,000 work units or 35 ms return `503 search_budget_exceeded` explicitly rather than a sub-optimal price (documented Phase 2 limit).
- **Single gateway / Postgres primary**: the Compose deployment runs one gateway and one Postgres primary (production HA path in [ADR 0005](docs/decisions/0005-single-tenant-and-availability.md)).
- **Plain HTTP on private Compose network**: service-to-service traffic uses `P3-Signature` HMAC over plain HTTP on the internal Docker network; TLS/mTLS termination is expected in front of the gateway and between services in production.
- **`k6` not installed locally**: `harness/load/quote_load.js` is shipped and ready for `k6`; live Compose gateway load was measured with `harness/chaos`.
- **Next steps**: enable `opt.memo` / `opt.dominance` after oracle verification to expand dense-overlap coverage, run `k6` with ≥ 4 till credentials (or raised `P3_RATE_SERVICE`), and add TLS/mTLS termination.

---

## Evaluation Levels

| Level | Criteria |
| :--- | :--- |
| **Level 1 · Pass** | Support all rule types, enforce item-use and promotion exclusivity, pass all 40 golden carts, and explain each pricing decision. |
| **Level 2 · Strong** | Publish rule versions atomically and replay old quotes, enforce customer redemption limits across replicas, and reach p95 under 50 ms at the target load. |
| **Level 3 · Exceptional** | Simulate how draft rules would price past orders, or use property-based tests to prove line discounts always sum to the total discount. |
