# API contracts

Companion to [DESIGN.md](../DESIGN.md). JSON over HTTP; money in integer minor units; times RFC 3339 UTC. All requests go through the gateway. The full contract is [openapi.yaml](openapi.yaml) (hand-written; a test checks it against the gateway's and replicas' routes in both directions and decodes every request example with the real decoders).

## Common

| Header | Use |
|---|---|
| `Authorization: Bearer <service or user token>` | caller identity ([security.md](security.md)) |
| `X-Customer-Token` | verified customer identity (data plane) |
| `Idempotency-Key` | required on redeem, refund, publish, revoke; optional on `POST /quotes` (same key → same quote) |

Error body: `{"error": {"code": "search_budget_exceeded", "message": "...", "details": {...}}}`. Every service error has one mapping in `internal/httpapi` (`errorTable`); a test fails when an exported service error has none, so nothing reaches a client as an accidental `500`.

Request rules: JSON only, at most 256 KiB (drafts 1 MiB); unknown fields (with the JSON path), duplicate keys, trailing data and nesting deeper than 32 are `400 invalid_request`; a `price`, `unit_price` or `amount` on a cart line is `400 price_not_accepted` (checked first); quote, order and draft IDs with the wrong format are `404` before any lookup; `Idempotency-Key` is 1–128 printable ASCII characters.

| Status | Codes |
|---|---|
| 400 | `invalid_request` (with the JSON path), `cart_too_large`, `price_not_accepted`, `unknown_sku`, `invalid_units` |
| 401 / 403 | `unauthenticated`, `bad_signature` (replica: missing or invalid gateway signature), `forbidden`, `customer_mismatch` |
| 404 | `not_found` |
| 409 | `price_changed` (body has the revised quote and one reason), `quote_expired` (body has a fresh quote), `quote_already_redeemed`, `unit_already_refunded` (body names the units), `version_conflict` |
| 413 | `payload_too_large` (body over 256 KiB) |
| 422 | `idempotency_key_reused`, `rule_validation_failed` (every error with its JSON path) |
| 429 | `rate_limited` (with `Retry-After`) |
| 503 | `search_budget_exceeded`, `not_ready`, `retry_later`, `version_unavailable`, `replay_unsupported` (semantics version no longer available; alerts) |

Rules that need a customer (`customer_limit`, customer eligibility) are rejected in an anonymous quote's trace with `customer_required`; that is a trace reason, not an HTTP error.

## Data plane

### `POST /quotes`
```json
{"branch": "B04", "channel": "app",
 "lines": [{"sku": "shirt-blue", "qty": 2}, {"sku": "cap", "qty": 1}]}
```
`201`:
```json
{"quote_id": "q_01J…", "rule_version": 12, "catalog_version": 7, "semantics_version": 1, "search_version": 1, "evaluated_at": "2026-08-03T10:15:00Z",
 "redeem_by": "2026-08-03T10:30:00Z", "gross": 5000, "item_discount": 1600, "order_discount": 0, "total": 3400,
 "facts_provisional": false,
 "lines": [{"line": 0, "sku": "shirt-blue", "qty": 2, "unit_price": 2000, "discount": 1600, "paid": 2400,
            "units": [{"unit": 0, "paid": 1200, "discounts": [{"rule": "Y", "amount": 800}]},
                      {"unit": 1, "paid": 1200, "discounts": [{"rule": "Y", "amount": 800}]}]},
           {"line": 1, "sku": "cap", "qty": 1, "unit_price": 1000, "discount": 0, "paid": 1000, "units": [...]}],
 "trace": {"applied": [{"rule": "Y", "units": ["0#0", "0#1"], "saving": 1600}],
           "rejected": [{"rule": "X", "reason": "worse_total"}],
           "rule_version": 12, "catalog_version": 7},
 "trace_hash": "sha256:…"}
```
The quote is durable before `201` is returned. Quoting creates no order, claim or visit.

**Stamp and retry contract.** The gateway stamps the request once (`request_id`, rule, catalog, semantics and search versions, `evaluated_at`, work budget). Gateway retries after a replica failure reuse the stamp; a retry after a lost response returns the existing quote (`UNIQUE (caller_scope, request_id)`). The gateway derives `request_id` from the authenticated caller and its `Idempotency-Key`, so a client retry with the same key returns the same quote; the same key with a different request is `422 idempotency_key_reused`. Nothing is re-stamped, so a retry can never move a quote to a newer version or a later time.

### `GET /quotes/{id}/replay`
Reprices from saved inputs (priced cart, evaluation time, customer facts, rule, catalog and **semantics** versions, work budget). `200 {"quote_id", "match": true, "stored": {"total", "trace_hash"}, "replayed": {"total", "trace_hash"}}`; `match: false` is an incident (logged at error level, alert), never expected. `checkout.service` replays its own caller scope's quotes (another scope's quote is `404`); `admin` replays any.

### `POST /quotes/{id}/redeem`
Body `{}`; `Idempotency-Key` required; the customer comes from `X-Customer-Token` (none for an anonymous quote). Outcomes:

| Status | Body |
|---|---|
| `200` | `{"order": {"order_id", "quote_id", "total", "units": [{"line", "unit", "paid"}]}}` |
| `409 price_changed` | `{"reason", "quote": {revised quote}}`; reason is one of `revoked`, `limit_used`, `facts_unavailable`, `eligibility_changed`. The revised quote keeps the original rule and catalog versions; nothing is written but the quote and the outcome |
| `409 quote_expired` | `{"quote": {fresh quote}}` at the active versions |
| `409 quote_already_redeemed` | no order details (another principal redeemed it) |

The body is the operation's stored response: a retry with the same key returns the same bytes and status. Stored responses carry their own `"status"` and, for a `409`, `"code"` (for example `{"status": 409, "code": "price_changed", "reason": "limit_used", "quote": {…}}`) instead of the common error envelope, because they are business outcomes stored with the operation, not request errors. The same key with another quote is `422 idempotency_key_reused`.

### `POST /orders/{id}/refunds`
```json
{"units": [{"line": 0, "unit": 1}]}
```
`Idempotency-Key` required. **All or nothing.** `200 {"refund": {"refund_id", "order_id", "amount": 1200, "units": [{"line": 0, "unit": 1, "paid": 1200}]}}`: each unit refunds its stored `paid` amount. If any requested unit is already refunded: `409 unit_already_refunded` with `{"units": [[line, unit], …]}` naming those units, and none of the others are refunded. Unknown, duplicate or another order's units: `400 invalid_units`. Refunds never restore customer-limit claims or visits. As for redeem, the body is the stored response and retries return the same bytes.

## Control plane

| Endpoint | Role | Purpose |
|---|---|---|
| `POST /control/drafts` / `PUT /control/drafts/{id}` | `marketing.editor` | store a draft: `{"kind": "rules" \| "catalog", "document": {…}}`, stored as given with its checksum; every author is recorded |
| `GET /control/drafts/{id}` | editor, publisher | read a draft, its checksum and editors |
| `POST /control/drafts/{id}/validate` | editor | every validation error with JSON path; complexity limits |
| `POST /control/drafts/{id}/simulate` | editor | **Level 3 feature** ("what would last week's orders have cost under this draft?"). Body (optional) `{"days": 7, "max_orders": 10000}`. Corpus: the window's orders (at most 10,000) **plus** the generator benchmark corpus (representative and adversarial specs, 200 carts each), so it is never empty. Each order is repriced at its `redeemed_at` with the facts saved on its quote (an approximation: checkout's facts are not stored separately). Rule drafts reprice the saved priced lines; catalog drafts reprice the saved SKUs and quantities at the draft's prices for the order's branch, and report SKUs missing from the draft. Returns old vs new totals, per-rule usage, the budget-error rate over the whole corpus, p95 pricing time and `publishable`; stored with the draft checksum. One simulation runs at a time on its own pool (`GOMAXPROCS/4`) behind a bounded queue (`429` when full) |
| `POST /control/drafts/{id}/publish` | `marketing.publisher` | orchestrated by the gateway: prepare on every replica (`POST /internal/prepare`, checksums checked; a failure or a 10 s timeout marks the publish `failed` and leaves the active pair unchanged, `409`), activation, pointer swap ([database.md §5](database.md#5-publish-control-plane-via-gateway)). `Idempotency-Key` required (same key → same publish). Refused `422` without a simulation of this exact draft checksum that is publishable (budget-error rate ≤ 0.1 %, no other errors); `403` when the publisher is **any** editor of the draft (four-eyes, on unless `P3_FOUR_EYES=false`) |
| `POST /control/revocations/{rule_id}` | `marketing.emergency` | immediate withdrawal; body `{"reason"}`, `Idempotency-Key` required; repeating it is a no-op |
| `GET /control/versions`, `GET /control/versions/{kind}/{v}` | editor, publisher | list versions and the active pair; read one immutable version (`kind` = `rules` or `catalog`) |
| `GET /control/audit?before=&limit=` | `admin` | audit log, newest first |
| `POST /control/credentials`, `POST /control/credentials/{kid}/rotate`, `DELETE /control/credentials/{kid}` | `admin` | issue, rotate, revoke service tokens and signing keys ([security.md §8](security.md#8-credential-lifecycle)) |

## Operations

`GET /healthz` (process alive), `GET /readyz` (replica: active version loaded, facts cache ready, database answers, not draining; gateway: active pointer loaded and a replica ready). `GET /metrics` (Prometheus) and `/debug/pprof/*` are served on the **admin port** only (`P3_ADMIN_ADDR`, default `:9090`, never published by Compose to the host except for the demo's Prometheus).

Replica-only: `POST /internal/prepare` `{"rule_version", "catalog_version"}` → `{"rule_checksum", "catalog_checksum"}` (principal `system:gateway`; never routed publicly).
