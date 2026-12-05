# ADR 0010: Hand-written Prometheus text format and signed `P3-Traceparent` header

Status: accepted (phase 7)

## Context
Phase 7 adds per-stage request observability (structured logs, Prometheus metrics, and trace context propagation) across the gateway and replicas without regressing the hot path's p95 latency (< 0.2 ms overhead, < 1% CPU).

Two design choices were open:
1. **Metrics exposition**: `prometheus/client_golang` versus a hand-written Prometheus text format exporter.
2. **Trace propagation**: standard unsigned `traceparent` versus a `P3-Traceparent` header between gateway and replicas.

## Decision
1. **Hand-written Prometheus text format** (`internal/observability`):
   - Zero external dependencies added to `go.mod`.
   - Fixed-bucket lock-free/atomic histograms with `Observe` measured at **4.3 ns/op, 0 B/op, 0 allocs/op**, keeping per-stage instrumentation off the allocation profile of the pricing hot path.
   - Served exclusively on the admin port (`P3_ADMIN_ADDR`, default `:9090`), never on the public port.

2. **`P3-Traceparent` header**:
   - The gateway generates or validates incoming W3C `traceparent` and forwards it to replicas as `P3-Traceparent`.
   - Because the gateway already signs all `P3-*` headers in its canonical HMAC string, `P3-Traceparent` is authenticated end-to-end between gateway and replicas with no change to the signing specification and without trusting unauthenticated `traceparent` headers on internal hops.

## Consequences
- `go.mod` remains minimal (no Prometheus client dependency tree).
- New metrics or histogram buckets are registered explicitly in `internal/observability`.
- Replicas trust `P3-Traceparent` only after verifying the gateway HMAC signature.
