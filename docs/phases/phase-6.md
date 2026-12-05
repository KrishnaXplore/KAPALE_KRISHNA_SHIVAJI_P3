# Phase 6: Production API layer

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ |
| Result / commit | `142efd6` + isolation follow-up |

## Goal and scope

Put HTTP, authentication and the gateway in front of the Phase 4–5 services. Packages: `internal/httpapi` (replica handlers), `internal/gateway` (authentication, authorisation, rate limiting, stamping, routing). Binaries: `p3 gateway`, `p3 replica`.

The replicas keep every correctness guarantee from Phases 4–5; this phase must not move any of it into HTTP code. Handlers decode, call `quotes`, `checkout` or `control`, and encode. The gateway is the only component that authenticates callers; replicas trust only the gateway's signature.

**Where things run.**
- **Gateway** (one instance): authentication, rate limits, stamping, routing, and publish orchestration (prepare on every replica, then activation).
- **Replicas:** the data plane and the control-plane endpoints (drafts, validate, simulate, versions, audit, credentials, revoke). Simulation runs on a replica's separate pool, never on the gateway.
- **Single-gateway limit:** the gateway's version swap is the linearization point only because there is one gateway. Several gateways would need a shared admission epoch, which is out of scope; record this as a limitation.

Out of scope (Phase 7): Docker images and Compose, Prometheus metrics, tracing, pprof, graceful-shutdown drills. Phase 6 still provides `/healthz` and `/readyz`, because the gateway routes on readiness.

## Contract updates (do these first)

Update `docs/api.md` to match the Phase 5 behaviour before writing handlers:

- **Refunds** name exact units, all or nothing: `{"units": [{"line": 0, "unit": 1}, …]}` → `200` with the refund, or `409 unit_already_refunded` naming the already-refunded units (none of the others are refunded). Unknown, duplicate or foreign units → `400 invalid_units`. Remove the `items`/`qty` partial form.
- **Redeem** outcomes:
  - `200` with the order
  - `409 price_changed` with a revised quote and one reason: `revoked`, `limit_used`, `facts_unavailable` or `eligibility_changed`. Remove `facts_changed`.
  - `409 quote_expired` with a fresh quote at the active versions
  - `409 quote_already_redeemed` without order details
- Add `unit_already_refunded`, `invalid_units`, `customer_required`, `payload_too_large` (`413`), `bad_signature` (replica, `401`) and `version_unavailable` (`503`) to the error table.

## 1. Identity and authorisation (gateway)

**Service tokens** (app, till, support tools):
- Bearer tokens of the form `p3s_<kid>_<secret>`. The `credentials` row holds the SHA-256 of the secret, the scopes, the expiry and `revoked_at`.
- The gateway compares the hash in constant time.
- Scopes give the identity, role and binding: `service:till-b04` (required, exactly one), `role:checkout.service`, `branch:B04`, `channel:app`, `role:refund.branch`, `role:refund.any`.
- **Identity is the service name, not the credential.** A rotated token gets a new credential ID but keeps its `service:` scope, so quotes, orders, replays and idempotent operations made with the old token still belong to the caller. The credential ID only authenticates; it is logged and audited, never used for ownership.
- The revoked set is cached in memory and refreshed by `NOTIFY credentials_changed` and a 30 s poll. A revoked token stops working within 30 s.

**Bootstrap and test tokens.**
- `p3 credentials issue --service <name> --scope … --expires <≤90d>` writes a credential directly to the database and prints the secret once. This is how the first `admin` credential exists; it is audited as `system:cli`.
- `p3 token --kind sso|customer --sub … [--roles …]` mints JWTs with a local EdDSA key. It is a development and test tool: the gateway trusts it only when that key's JWKS is configured, and Compose (Phase 7) marks it as demo-only.

**Marketing users:**
- An SSO token: a JWT signed EdDSA by a configured issuer key, with a `roles` claim.
- Roles are read per request; no role cache.

**Customer token** (`X-Customer-Token`):
- A JWT. Accept `alg` EdDSA only; never `none` and never HMAC.
- Verify `iss`, `aud`, `exp` and `nbf`, with 60 s clock skew.
- Keys come from a JWKS file or URL cached with a TTL of 10 min or less, selected by `kid`.
- The customer ID is the token's `sub`, never a body field. A body that contains `customer_id` → `400 invalid_request`.

**Principal passed to the replica:**
- `principal_id`: `svc:<service name>` for services, `user:<sub>` for users. Stored on orders, refunds and operations.
- `caller_scope`: the same value. Quotes, replay and idempotency are scoped by it.
- `credential_id`: for the audit log and logs only.
- The roles, branch and channel bindings, and the verified customer ID.
- Never a value starting with `internal:` (`quotes.InternalScopePrefix`).

**Role matrix** (`docs/security.md` §4), enforced at the gateway and re-checked on the replica from the signed principal:

| Endpoint | Allowed | Extra check |
|---|---|---|
| `POST /quotes` | `checkout.service` | the request's branch and channel equal the token's bindings |
| `GET /quotes/{id}/replay` | `checkout.service` (own caller scope), `admin` | |
| `POST /quotes/{id}/redeem` | `checkout.service` | the quote's caller scope is the caller's; the quote's customer is the verified customer or both are anonymous (else `403 customer_mismatch`); the quote's branch and channel equal the bindings |
| `POST /orders/{id}/refunds` | `checkout.service` (orders it redeemed), `refund.branch` (orders whose quote has its branch), `refund.any` | owner check done by `checkout` from the stored order, never from the request |
| drafts, validate, simulate, `GET /control/versions*` | `marketing.editor` | |
| publish | `marketing.publisher` | four-eyes: the publisher must not be any editor of the draft (every `POST`/`PUT` author is recorded) unless `P3_FOUR_EYES=off` |
| `POST /control/revocations/{rule_id}` | `marketing.emergency` | |
| `GET /control/audit`, credentials | `admin` | |

`checkout.Refund` gains the branch and `refund.any` rules: it takes the order's branch from its quote under the order lock.

## 2. Gateway → replica

- **Stamp headers** (quotes): `P3-Request-Id`, `P3-Rule-Version`, `P3-Catalog-Version`, `P3-Semantics-Version`, `P3-Search-Version`, `P3-Evaluated-At` (RFC 3339, µs), `P3-Work-Budget`. The gateway sets them once. Retries resend the same values (`docs/database.md`, "Quote retries and the stamp").
- **Principal header** `P3-Principal`: compact JSON of the principal (§1).
- **Signature** `P3-Signature: kid=<kid>,ts=<unix>,sig=<hex>`. The signature is HMAC-SHA256 over:
  - method, path and raw query
  - the SHA-256 of the body
  - every `P3-*` header in sorted order
  - `ts`
- **Replica checks:**
  - It accepts a configured set of `kid`s; two at once during rotation.
  - It rejects a `|now − ts|` above 30 s and a missing or unknown `kid` or bad signature with `401 bad_signature`, before decoding the body.
  - Comparison is constant time.
- **Routing:**
  - Round robin over replicas whose `/readyz` passed in the last probe (every 1 s).
  - Keep-alive pool per replica (`MaxIdleConnsPerHost` ≥ the expected concurrency).
- **Retries:**
  - `POST /quotes`: retried once, on another ready replica, on a connection failure or `503 not_ready`, with the same stamp.
  - Redeem, refund, publish and revoke: retried only on a connection failure before any response byte, with the same `Idempotency-Key`. The operation row makes that safe.
  - Never retry after a `5xx` from a handler that may have committed.
- **Publish orchestration** (`docs/database.md` §5): the gateway calls `POST /internal/prepare` (`{"rule_version", "catalog_version", "checksums"}`) on every replica. Each replica loads and compiles the versions and answers with the checksums. Any failure or a timeout of 10 s or more marks the publish `failed`. Then the gateway runs activation and swaps its pointer. `/internal/*` routes are replica-only: signed, never reachable through public gateway routes, and listed in the OpenAPI document under an `internal` tag.
- **Version pointer:** `active_pointer`, re-read on publish (the gateway performs the activation step) and polled every 5 s as a backstop.

## 3. Replica handlers

- `POST /quotes`, `GET /quotes/{id}/replay`, `POST /quotes/{id}/redeem`, `POST /orders/{id}/refunds`, `POST /internal/prepare`, the control-plane endpoints of §6, `GET /healthz`, `GET /readyz`.
- `/readyz` is ready only when all of these hold:
  - the active version is loaded
  - the facts cache is ready (listener up and reconciled, Phase 5)
  - the database pool answers
- **Stored responses:** redeem and refund bodies are exactly the operation's stored response bytes (Phase 5 stores them as text). The status comes from the stored response. A retry is byte-identical to the first answer. Handlers must not re-encode them.
- Quote responses encode directly from the stored row and result (no intermediate maps), following the `docs/api.md` shape.

## 4. Request validation and limits

- **Body:** at most 256 KiB, else `413 payload_too_large`.
  - JSON only (`Content-Type: application/json`).
  - Unknown fields → `400 invalid_request` with the JSON path.
  - Duplicate keys → `400`; trailing data → `400`.
- **Cart:** at most 100 lines, at most 99 per line, at most 500 units (`400 cart_too_large`). A non-integer or non-positive qty → `400`.
- Any `price`, `unit_price` or `amount` field on a line → `400 price_not_accepted`. This check runs before the unknown-field check, so a price field always gets `price_not_accepted`, never `invalid_request`.
- **IDs:** quote and order IDs are checked against their formats before any lookup; a malformed ID → `404`.
- **Idempotency key:** 1–128 printable ASCII characters. Required on redeem, refund, publish and revoke (`400` if missing).
- **Rate limits** (gateway): an in-memory token bucket per principal. Defaults: 200 req/s burst 400 for services, 20 req/s burst 40 for users, both configurable. A breach → `429 rate_limited` with `Retry-After`.
- **Concurrency:** quote work on a replica is bounded by a worker pool sized from measured CPU. When full, return `503 retry_later` at once rather than queueing past the budget.

## 5. Error mapping

One table in `internal/httpapi` maps every service error. A test fails if a returned error has no mapping (no accidental `500`).

| Error | Status, code |
|---|---|
| `checkout.ErrForbidden`, role or binding failure | `403 forbidden` |
| customer mismatch | `403 customer_mismatch` |
| `checkout.ErrNotFound`, `postgres.ErrNotFound` | `404 not_found` |
| `checkout.ErrInvalidUnits` | `400 invalid_units` |
| `checkout.ErrKeyReused`, `quotes.ErrIdempotency` | `422 idempotency_key_reused` |
| `checkout.ErrRetryLater` | `503 retry_later` |
| `quotes.ErrVersionUnavailable` | `503 version_unavailable` |
| `quotes.ErrUnsupported` (replay) | `503 replay_unsupported` |
| search budget exceeded | `503 search_budget_exceeded` |
| `catalog` unknown SKU or missing branch price | `400 unknown_sku` |
| rule validation | `422 rule_validation_failed` with every JSON path |
| stale publish epoch | `409 version_conflict` |
| `quotes.ErrBadStamp`, malformed `P3-*` header | `400 invalid_request` (a gateway bug; logged at error level) |
| `quotes.ErrReservedScope` | `403 forbidden` (cannot come from the gateway; defence in depth) |
| replica not ready | `503 not_ready` |
| rate limit | `429 rate_limited` with `Retry-After` |
| body over 256 KiB | `413 payload_too_large` |
| client cancelled (`context.Canceled`) | nothing is written to the client; logged, not counted as an error |
| simulation queue full | `429 rate_limited` |

Every error body follows `{"error": {"code", "message", "details"}}`. The message never includes SQL, stack traces or secrets.

## 6. Control plane

- **Drafts:** `POST /control/drafts` and `PUT /control/drafts/{id}` (rules or catalog document, stored as given, with the editor recorded).
- **Validate:** every error with its JSON path, plus the complexity limits.
- **Simulate:**
  - **Corpus:** the orders in a window (default: the last 7 days, at most 10,000 orders) **plus** the generator benchmark corpus (`harness/generator`, the representative and adversarial specs, 200 carts each). The corpus is never empty, so the gate never divides by zero.
  - **Historical orders:** each order is repriced at its `redeemed_at`, with the facts saved on its quote (an approximation: checkout's facts are not stored separately; record this as a limitation).
  - **Rule drafts** reprice the saved priced lines.
  - **Catalog drafts** reprice the saved SKUs and quantities with the draft catalog's prices for the order's branch. A SKU or branch price missing from the draft counts as an error and is reported by SKU.
  - Returns old vs new totals, per-rule usage, the budget-error rate and p95 pricing time, and stores the result with the draft's checksum.
  - Runs on its own worker pool (default `GOMAXPROCS/4`, at least 1) with a bounded queue (`429` when full).
- **Publish:** `internal/control`'s prepare and activate, under the `Idempotency-Key`. It is refused (`422`) unless a simulation of this exact draft checksum exists and its budget-error rate over the whole corpus (historical plus benchmark) is 0.1% or less. Four-eyes failing → `403`.
- **Revoke:** `RevokeLocked` (Phase 5), with reason and principal, under the `Idempotency-Key`.
- **Versions:** list and get immutable rule and catalog versions.
- **Audit:** read `audit_log` (`admin`).
- **Credentials:** issue (the secret is shown once), rotate and revoke (`admin`), per `docs/security.md` §8.
- Every control-plane write appends `audit_log` with principal, time and checksum in the same transaction.

## 7. OpenAPI

`docs/openapi.yaml` is hand-written and covers every endpoint, header, request and response body, and error code above. A test loads it and checks both directions:
- every route the gateway and replicas register is in it
- every documented route is registered

Example bodies in it are decoded by the real decoders.

## Correctness acceptance

- [ ] **Customer identity.** The customer comes only from a verified token:
  - expired, wrong `aud` or `iss`, `alg: none`, HS256 and unknown `kid` → `401`
  - redeeming another customer's quote → `403 customer_mismatch`
  - `customer_id` in a body → `400`
  - a client-supplied price → `400 price_not_accepted`
- [ ] **Role matrix.** A table-driven test calls every endpoint with every role. The expected status is taken from §1's table, including:
  - refund ownership: own order, own branch, `refund.any`, another branch, another service
  - branch and channel binding mismatches
- [ ] **Credentials.**
  - A revoked or expired service token is rejected; revocation takes effect within 30 s (measured).
  - A rotated token works alongside the old one until that is revoked.
  - A quote created with the old token is redeemed, replayed and refunded with the new one (same `service:` identity); an idempotent retry across the rotation returns the stored response.
  - `p3 credentials issue` creates a working admin credential and an audit row.
- [ ] **Replica signature.**
  - Requests without a signature, with a bad one, an unknown `kid`, a skewed `ts`, or a body or header changed after signing → `401 bad_signature`.
  - Both `kid`s work during rotation.
- [ ] **Publish.**
  - Unauthenticated → `401`; wrong role → `403`.
  - No simulation, a simulation of a different checksum, or a budget-error rate above 0.1% → `422`.
  - The publisher being any editor of the draft (four-eyes on) → `403`.
  - Simulating with no historical orders still produces a rate (benchmark corpus).
  - A catalog draft missing a SKU used by a historical order reports it.
  - Prepare failing or timing out on one replica leaves the active version unchanged (`failed`).
  - Every publish, revoke and credential change has exactly one audit row.
- [ ] **Retries.**
  - A quote retried by the gateway after a replica is killed mid-request returns one quote with the original stamp.
  - A redeem retried after a dropped connection returns byte-identical bodies and creates one order.
- [ ] **Validation.** The fuzz targets `FuzzQuoteRequest`, `FuzzRefundRequest`, `FuzzControlDraft` and `FuzzGatewayHeaders` produce no `500` and no panic (60 s each in verification). Oversized, unknown-field, duplicate-key and trailing-data bodies get their typed errors.
- [ ] **Error mapping.** Every service error reaches a mapped status. A sweep of the handler tests finds no `500`.
- [ ] **OpenAPI.** Spec and routes match both ways.

## Latency and execution acceptance

- [ ] **API overhead under 2 ms p95.** Decode, validate, middleware and encode, with the service calls stubbed. Representative 30-line carts and maximum-size (100-line) carts.
  - Benchmarks report ns/op, B/op and allocs/op (means).
  - The p95 comes from a timed loop of 10,000 requests per case through `httptest`.
- [ ] **Gateway under 1 ms p95.** The same requests direct to a replica vs through the gateway (with signing), at 200 req/s. Report the difference in p50 and p95.
- [ ] **Keep-alive.** Over a 60 s run at 200 req/s, the count of new connections to replicas (`httptrace` `GotConn` with `Reused=false`) is at most the pool size.
- [ ] **Simulation isolation.** Run the quote load (`harness/quoteload`, 200/s) twice: with no simulation, and with simulations of 10,000 orders running back to back. Quote p95 rises by no more than 10% and stays within budget.
- [ ] **Rate limits.** A principal over its rate gets `429` at once (p95 under 1 ms) while another principal's p95 is unchanged.
- [ ] **Benchmarks.** Compare against `docs/results/phase-5/bench.txt` with the 20% regression gate: run `scripts/bench.sh docs/results/phase-6 docs/results/phase-5` (set Phase 5 as the baseline first with `scripts/verify.sh … --set-baseline` or by copying it). The unchanged pricing, quote and checkout benchmarks must not regress. New benchmarks get a quiet sequential run.
- [ ] Run `scripts/verify.sh phase-6` against PostgreSQL 16 in Docker and record any incomplete checks.

## Prompt

Implement Phase 6 using this file and the Phase 0–5 contracts. Make the `docs/api.md` contract updates first. Update `docs/security.md` and `docs/api.md` alongside any change to authentication, headers or error codes. Run the correctness tests, latency measurements, fuzzing and `scripts/verify.sh phase-6`. Record the results and limitations here and in `docs/PHASES.md`. The project owner commits and records the hash.

## Result

Commit `142efd6` added the checkout API, replica handlers, gateway, control service and OpenAPI specification.

- The original [race run](../results/phase-6/test.txt) passed the role matrix, replica signature and key rotation, publish, retry and OpenAPI tests. Credential revocation took effect in 34.3 ms in that run. All [six fuzz targets](../results/phase-6/fuzz.txt) passed their 60 s runs.
- [API measurements](../results/phase-6/api.txt) reported overhead p50/p95 of 123/296 µs for 30 lines and 366/546 µs for 100 lines. The gateway comparison measured a 100 µs p50 difference and a −54 µs p95 difference at 200 requests/sec. The gateway run opened zero new replica connections after warm-up. Rate-limited responses had a 112 µs p95, and the quiet principal's observed p95 stayed within its baseline during that run.
- The follow-up changed `internal/quotes`, `internal/postgres`, `harness/quoteload` and `scripts/verify.sh`. A matching quote retry can recover its saved response when admission inputs are unavailable. The harness now checks that seed redemptions create orders and includes the production-sized synthetic corpus. The verification script propagates failures from vet and the test, fuzz and API measurement stages. The focused PostgreSQL 16 race run passed for quotes, storage, the gateway and the replica API.
- The [first valid isolation measurement](../results/phase-6/quoteload-seeding-fix.txt) seeded 10,000 redeemed orders and completed 30 simulations of 10,400 carts. At 200 requests/sec, the worst quote p95 rose from 14.43 to 16.52 ms (+14.5%, against the +10% limit). The worst write p95 with simulation was 9.33 ms (8 ms limit). The follow-up query reads only the quote fields used by simulation, and the workers retain applied rules and totals for aggregation.
- The [benchmark comparison](../results/phase-6/compare.txt) found no significant regression over 20% against Phase 5 after quiet repeats. The benchmark script completed the measurements, then hit a permission error writing its final report to the temporary output directory. The comparison and regression check were regenerated from the saved samples. [Benchmark summary](../results/phase-6/bench-summary.txt)
- The [isolation rerun](../results/phase-6/quoteload-isolation-rerun.txt) completed 42 simulations of 10,400 carts, with zero unexpected errors. Quote-write p95 under simulation was 4.85–5.12 ms, within 8 ms. End-to-end quote p95 rose from 8.64 to 10.77 ms (+24.6%), so `SimCartsPerSecond` (500 carts/s default) was added to `internal/control/service.go` to pace background simulation work.
- The [final isolation run](../results/phase-6/quoteload-final.txt) (2× steady, 2× with-simulations, 6 simulations of 10,400 carts) met all gates: write-total p95 was 3.33–3.58 ms steady and 4.35–4.42 ms under simulation (target < 8 ms), and end-to-end quote p95 moved from 9.74 ms to 9.44 ms (-3.1%, within the +10% limit), with zero unexpected errors. PostgreSQL, control and gateway tests passed with the race detector.
