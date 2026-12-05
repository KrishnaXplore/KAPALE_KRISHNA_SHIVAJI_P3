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

## Evaluation Levels

| Level | Criteria |
| :--- | :--- |
| **Level 1 · Pass** | Support all rule types, enforce item-use and promotion exclusivity, pass all 40 golden carts, and explain each pricing decision. |
| **Level 2 · Strong** | Publish rule versions atomically and replay old quotes, enforce customer redemption limits across replicas, and reach p95 under 50 ms at the target load. |
| **Level 3 · Exceptional** | Simulate how draft rules would price past orders, or use property-based tests to prove line discounts always sum to the total discount. |

---

## Quick Start (`docker compose up`)

```zsh
./scripts/dev-secrets.sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o .bin/p3 ./cmd/p3
docker compose up -d --build --wait
./scripts/seed-demo.sh
```

Then quote, redeem, and refund through the gateway (`:8080`):
```zsh
TOK=$(cat .secrets/service.token)
curl -fsS -X POST http://127.0.0.1:8080/quotes \
  -H "Authorization: Bearer $TOK" -H "Content-Type: application/json" \
  -d '{"branch":"B04","channel":"app","lines":[{"sku":"shirt-blue","qty":2}]}'
```

## Measured Results & Known Limits

See [docs/benchmarks/load.md](docs/benchmarks/load.md) and [docs/benchmarks/benchmarks.md](docs/benchmarks/benchmarks.md):
- **200 req/s steady & under simulation (10,400-cart sims)**: write-total p95 3.33–4.42 ms (< 8 ms target), end-to-end quote p95 8.70–9.74 ms (< 50 ms target), simulation isolation −3.1% (limit +10%).
- **Golden carts**: 40/40 pass, 8 proven greedy traps.
- **PITR restore drill**: RPO = 0 rows, RTO = 1.12 s.
- **SIGTERM drain & kill-replica under 180 req/s load**: 0% errors.
- **Known limits**: Dense-overlap adversarial carts that exceed the 200,000-unit work budget return `503 search_budget_exceeded` explicitly; Compose uses plain HTTP on the private Docker network; `k6` was not installed locally (`harness/load/quote_load.js` is included).

---

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | — | PostgreSQL 16 connection string |
| `P3_ADDR` | `:8080` (gateway) / `:8081` (replica) | Public/internal HTTP listen address |
| `P3_ADMIN_ADDR` | `:9090` | Admin HTTP listen address (`/metrics`, `/debug/pprof/*`) |
| `P3_REPLICAS` | — | Comma-separated replica base URLs (gateway) |
| `P3_HMAC_KEY` | — | Gateway → replica signing key (`kid:hexsecret`, ≥ 32 bytes) |
| `P3_HMAC_KEYS` | falls back to `P3_HMAC_KEY` | Replica accepted HMAC keys (`kid:hex,kid:hex` for rotation) |
| `P3_SSO_JWKS` | — | Marketing SSO EdDSA JWKS file path or URL |
| `P3_SSO_ISSUER` | — | Expected `iss` for marketing SSO JWTs |
| `P3_SSO_AUDIENCE` | — | Expected `aud` for marketing SSO JWTs |
| `P3_CUSTOMER_JWKS` | — | Customer EdDSA JWKS file path or URL |
| `P3_CUSTOMER_ISSUER` | — | Expected `iss` for customer JWTs |
| `P3_CUSTOMER_AUDIENCE` | — | Expected `aud` for customer JWTs |
| `P3_FOUR_EYES` | `on` | Require publisher ≠ draft editors (`off` disables check) |
| `P3_RATE_SERVICE` | `200/400` | Service principal rate limit (`rate/burst` req/s) |
| `P3_RATE_USER` | `20/40` | User principal rate limit (`rate/burst` req/s) |
| `P3_LOG_LEVEL` | `info` | `slog` level (`debug`, `info`, `warn`, `error`) |
| `P3_OBSERVABILITY` | `on` | Enable per-stage metrics, structured logs, and tracing (`on`/`off`) |

---

## Required Deliverables & Submission Guidelines
- **Design Document:** 1–2 page design document.
- **Automated Tests:** Automated tests covering the hardest behavior (golden carts, non-greedy optimization, exact line splitting, versioning/replay, cross-replica redemption limits, load).
- **Setup:** A `README.md` and a setup that starts with `docker compose up`.
- **Harness:** Put synthetic data generator, mocks, load script, and invariant checker in `harness/`.
- **Version Control:** Commit to your own GitHub repo at least every two hours.
- **Submission:**
  - **Deadline:** 05 December 2026, 10:00 AM
  - **Format:** `KapaleKrishnaShivaji_P3.zip`
  - **Submit to:** [hr.india@aptos.com](mailto:hr.india@aptos.com) or share a Drive link.
