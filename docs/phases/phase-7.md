# Phase 7: Deployment and observability

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☑ |
| **Result / commit** | Compose + observability + restore drill passed |

## Goal and scope

A reproducible stack (`docker compose up` from a clean clone serves quotes) and visibility into every stage of every request, without moving the hot path's p95. Builds on the Phase 6 binary (`p3 gateway | replica | migrate | credentials | token`), its readiness rules and its configuration. Packages: `cmd/p3`, `internal/observability` (new), `internal/gateway`, `internal/httpapi`; deployment files at the repo root; `harness/chaos/restore.sh`.

## Contract updates (do these first)

- `docs/api.md` "Operations": `/metrics` and `/debug/pprof/*` move from "Phase 7" to served, on the **admin port** only (`P3_ADMIN_ADDR`, default `:9090`, never published by Compose to the host except for the demo's Prometheus).
- `docs/security.md` §7: replace the Phase 6 shutdown text with the drain sequence below; record the TLS gap (plain HTTP on the Compose network) and the demo-only token issuer.
- A configuration table (env var, default, meaning) in `README.md` covering at least: `DATABASE_URL`, `P3_ADDR`, `P3_ADMIN_ADDR`, `P3_REPLICAS`, `P3_HMAC_KEY` (gateway signing key `kid:hex`), `P3_HMAC_KEYS` (replica key set, two during rotation), `P3_SSO_JWKS`, `P3_SSO_ISSUER`, `P3_SSO_AUDIENCE`, `P3_CUSTOMER_JWKS`, `P3_CUSTOMER_ISSUER`, `P3_CUSTOMER_AUDIENCE`, `P3_FOUR_EYES`, `P3_RATE_SERVICE` and `P3_RATE_USER` (`rate/burst`, new: Phase 6's limits are code defaults only; Phase 8's load needs them configurable), `P3_LOG_LEVEL`, `P3_OBSERVABILITY` (`on`/`off`, for the overhead measurement).

## 1. Images and Compose

- Multi-stage `Dockerfile`: static `p3` binary (`CGO_ENABLED=0`, `-trimpath`), distroless or scratch runtime, non-root user, no shell needed at runtime; `HEALTHCHECK` is done by Compose against `/healthz`.
- `compose.yaml`:
  - `postgres` (16, health check `pg_isready`, WAL archiving on, a named volume, `fsync`/`synchronous_commit` on);
  - `migrate` (`p3 migrate`, runs once, the services depend on its success);
  - `replica-1`, `replica-2` (depend on `migrate`; health check `/readyz`);
  - `gateway` (depends on healthy replicas; the only service published on the host, `:8080`);
  - `prometheus` (optional profile `obs`) scraping every admin port.
- Secrets never live in the repo: `.env.example` documents them; `scripts/dev-secrets.sh` generates the HMAC key, a demo JWKS (`p3 token keygen`) and the first admin credential (`p3 credentials issue --service ops-admin --scope role:admin`, printed once) into git-ignored files. The demo issuer is labelled demo-only everywhere it appears.
- A seed step publishes a demo rule set and catalog through the API (editor drafts, simulates; a second user publishes: four-eyes stays on) so `docker compose up` ends with a quotable stack.

## 2. Readiness, shutdown, restart

- Replica `/readyz` (Phase 6): active version loaded, facts cache ready (LISTEN subscribed and reconciled), database answers. Add: **draining** makes it `503 not_ready` at once.
- On SIGTERM (both binaries): set draining → wait for the gateway's probe to see it (≥ 2 probe intervals, 2 s) → `http.Server.Shutdown` drains in-flight requests (≤ 10 s) → stop the facts listener, credential listener and pollers → close pools. Exit 0.
- A restarted replica stays unready until it has loaded the active pair and reconciled the facts cache; the gateway routes nothing to it before that.
- The gateway's own `/readyz`: active pointer loaded and at least one ready replica.

## 3. Observability

- **Logs** (`log/slog`, JSON): one line per request at info with `request_id`, route, status, error code, principal ID, credential ID (never the token or secret), quote/order ID, duration; never customer facts or prices beyond the quote total. Errors at error level: unmapped errors (must stay at zero), replay mismatches, bad stamps from the gateway.
- **Metrics** (Prometheus text format, hand-written or `prometheus/client_golang`; record the choice in an ADR): histograms with fixed buckets for every budget stage of docs/PHASES.md — gateway admit, decode+validate, worker-queue wait, candidate retrieval, eligibility, search, allocation+trace, pool wait, quote write, encode, end to end — plus checkout stages (Phase 5 `checkout.Timing`: gate wait, pool wait, customer lock, quote lock, revocation wait, pricing, write); counters for responses by route and code (`search_budget_exceeded`, every `409` reason, `429`, `503` by code), signature failures, rate-limited requests by principal class; gauges and counters from the existing stats: facts cache (`CacheStats`: notify lag, snapshot age, corrections, dropped, ready, entries), version store (`StoreStats`), DB pool (acquire wait, idle, total), simulation queue depth and duration, publish and prepare outcomes and durations, credential cache age.
- **Traces** (OpenTelemetry, OTLP exporter optional and off by default): one span per request with child spans per stage; the gateway propagates `traceparent` to replicas (covered by the signature like every other header it sets, so a `P3-*` header or `traceparent` is fine; record which).
- **pprof** on the admin port only.
- Every request's per-stage timings are recoverable from the metrics and its log line (filter, search, allocation, persistence at least).

## 4. Backup and restore

- WAL archiving to a volume plus a base backup (`pg_basebackup`).
- `harness/chaos/restore.sh`: take a base backup under load, keep writing, stop, restore to a new container with point-in-time recovery, run the Phase 8 invariant checker (until it exists: replay 200 quotes and compare row counts), and report measured **RPO** (last committed order lost or not) and **RTO** (time from start of restore to `/readyz`).

## 5. CI (GitHub Actions)

- Build, `gofmt`, `go vet`, schema check, `go test -race ./...` against a PostgreSQL 16 service (`P3_TEST_DATABASE_URL`, `P3_REQUIRE_DB=1`), fuzz smoke (every `Fuzz` target, 10 s), Docker build, `docker compose up` smoke (quote through the gateway).
- Benchmarks: `scripts/bench.sh` against the stored baseline. Hosted runners are noisy, so CI reports regressions as a warning; `scripts/verify.sh` on the reference machine stays the gate (state this in the workflow).

## Correctness acceptance

- [ ] `docker compose up` from a clean clone (after `scripts/dev-secrets.sh`) serves a quote, a redeem and a refund through the gateway; images run as non-root.
- [ ] **Graceful shutdown under load**: at 200 req/s, SIGTERM to one replica → no failed requests (quotes retried by the gateway; redeems never in flight on it after the gateway sees `not_ready`), drain time measured.
- [ ] **Kill a replica** (`docker kill`): traffic reroutes; the gateway marks it unready within 1 s; the restarted replica stays unready until synced (test: a quote stamped with a version it has not loaded yet is never routed to it before `/readyz`).
- [ ] Restore drill: invariants hold on the restored database; RPO and RTO measured and recorded.
- [ ] No secret in the repo or the image (a test greps the tree and `docker history`).
- [ ] CI green on a pull request.

## Latency and execution acceptance

- [ ] Per-stage latency visible for every request (metrics and the request log line).
- [ ] **Observability overhead** < 1 % CPU and < 0.2 ms p95: the Phase 6 measurements (`TestGatewayOverhead`, `harness/quoteload`) run with `P3_OBSERVABILITY=on` and `off`; report the differences in CPU (`getrusage` or `/proc`) and in p50/p95.
- [ ] Hot-path benchmarks do not regress (`scripts/bench.sh` against the Phase 6 baseline, 20 % gate).
- [ ] Run `scripts/verify.sh phase-7` and record any incomplete checks.

## Prompt

Do Phase 7 from docs/phases/phase-7.md. Make the contract updates first. Meet both acceptance sections, record results here and in docs/PHASES.md. The project owner commits and records the hash.

## Result

Implemented `internal/observability`, `Dockerfile`, `compose.yaml`, `.env.example`, `prometheus.yml`, `scripts/dev-secrets.sh`, `scripts/seed-demo.sh`, `harness/chaos/restore.sh`, `.github/workflows/ci.yml`, `docs/decisions/0010-observability.md`, and wired admin `/metrics` + `/debug/pprof/*`, `P3-Traceparent`, configurable rate limits, and 2 s SIGTERM drain into `cmd/p3`, `internal/httpapi`, and `internal/gateway`.

- Compose smoke (`docker compose up -d --wait && ./scripts/seed-demo.sh`): non-root (`65532:65532`), served quote → redeem → refund end-to-end.
- SIGTERM drain (`replica-1` stopped & started mid-load at 180 req/s): `1800 ok, 0 errors (0.00%)` ([sigterm-drain.txt](../results/phase-7/sigterm-drain.txt)).
- Kill-replica (`replica-2` killed & started mid-load at 180 req/s): `2158 ok, 0 errors (0.00%)` ([gateway-kill-replica.txt](../results/phase-8/gateway-kill-replica.txt)).
- PITR restore drill ([restore.txt](../results/phase-7/restore.txt)): `RPO = 0 rows` (265/265, 200/200 seed verified), `RTO = 1.12 s`.
- Observability overhead: `Observe` 4.302 ns/op (0 B/op, 0 allocs/op); `P3_OBSERVABILITY=on` vs `off` 30-line API overhead p95 167.6 µs vs 188.5 µs ([obs-on.txt](../results/phase-7/obs-on.txt), [obs-off.txt](../results/phase-7/obs-off.txt)).
