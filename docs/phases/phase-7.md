# Phase 7: Deployment and observability

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Reproducible stack and visibility into every stage.

## Deliverables
- Multi-stage Dockerfile (static binary, non-root), `compose.yaml`: gateway, 2 replicas, PostgreSQL 16 with health checks.
- Readiness: a replica serves only after loading the active version and subscribing to NOTIFY.
- Structured logs (`log/slog`), Prometheus metrics (per-stage histograms, budget errors, 409s, lock waits, pool waits), OpenTelemetry traces, pprof on an admin port.
- CI (GitHub Actions): build, `go test -race`, vet, fuzz smoke, benchmark regression check.

## Correctness acceptance
- Graceful shutdown: unready → drain in-flight → close pools; tested under load.
- WAL archiving + base backup; restore drill script with measured RPO/RTO.
- `docker compose up` from a clean clone serves quotes.
- Killing a replica: traffic reroutes; restarted replica stays unready until synced.

## Latency / execution acceptance
- Per-stage latency visible for every request (filter, search, allocation, persistence).
- Observability overhead < 1 % CPU and < 0.2 ms p95 (measured with it on/off).

## Prompt
Do Phase 7 from docs/phases/phase-7.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
