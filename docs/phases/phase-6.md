# Phase 6: Production API layer

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
HTTP for data plane and control plane. Packages: `internal/httpapi`, `internal/gateway`.

## Deliverables
- Data plane: `POST /quotes`, `GET /quotes/{id}/replay`, `POST /quotes/{id}/redeem`, `POST /orders/{id}/refunds`.
- Control plane: drafts, validate, **simulate** (price historical orders under a draft), publish, list/get versions — authenticated (bearer tokens with roles), audited.
- Strict request validation with size limits; typed error codes; OpenAPI document.
- Gateway: version + time stamping, routing, readiness-aware retries, per-client rate limiting.

## Correctness acceptance
- Customer ID only from a verified customer token; mismatch → 403. Client-supplied prices → 400.
- Role matrix (docs/security.md §4) tested per endpoint, incl. refund ownership.
- Replicas reject requests without the gateway HMAC.
- Unauthenticated or unauthorised publish rejected; every publish audited.
- Malformed requests rejected with typed errors; no 500 on bad input (fuzzed).

## Latency / execution acceptance
- API overhead (decode + encode + middleware) < 2 ms p95.
- Gateway adds < 1 ms p95; keep-alive connection reuse verified.
- Simulation runs on a separate bounded worker pool and cannot raise quote p95.

## Prompt
Do Phase 6 from docs/phases/phase-6.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
