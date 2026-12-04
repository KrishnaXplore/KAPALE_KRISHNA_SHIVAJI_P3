# API contracts

Companion to [DESIGN.md](../DESIGN.md). JSON over HTTP; money in integer minor units; times RFC 3339 UTC. All requests go through the gateway. An OpenAPI document is generated in phase 6.

## Common

| Header | Use |
|---|---|
| `Authorization: Bearer <service or user token>` | caller identity ([security.md](security.md)) |
| `X-Customer-Token` | verified customer identity (data plane) |
| `Idempotency-Key` | required on redeem, refund, publish, revoke; optional on `POST /quotes` (same key → same quote) |

Error body: `{"error": {"code": "search_budget_exceeded", "message": "...", "details": {...}}}`.

| Status | Codes |
|---|---|
| 400 | `invalid_request`, `cart_too_large`, `price_not_accepted`, `unknown_sku` |
| 401 / 403 | `unauthenticated`, `forbidden`, `customer_mismatch` |
| 404 | `not_found` |
| 409 | `price_changed` (body has the revised quote), `quote_expired`, `quote_already_redeemed`, `version_conflict` |
| 422 | `idempotency_key_reused`, `rule_validation_failed` (every error with its JSON path) |
| 429 | `rate_limited` |
| 503 | `search_budget_exceeded`, `not_ready`, `retry_later`, `replay_unsupported` (semantics version no longer available; alerts) |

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
Reprices from saved inputs (priced cart, evaluation time, customer facts, rule, catalog and **semantics** versions, work budget). `200 {"match": true, "quote": {...}, "replayed": {...}}`; `match: false` is an incident (alert), never expected.

### `POST /quotes/{id}/redeem`
Body `{}`; `Idempotency-Key` required. `200 {"order_id": …, "total": …, "units": [...]}` or `409 price_changed` with `revised_quote` and the reason (e.g. `limit_used`, `revoked`, `facts_changed`). A retry with the same key returns the original response.

### `POST /orders/{id}/refunds`
```json
{"items": [{"line": 0, "qty": 1}]}
```
`201 {"refund_id": …, "amount": 1200, "units": [{"line": 0, "unit": 1, "amount": 1200}]}`. Refunds the unrefunded units of the line in stable order, at their stored `paid`.

## Control plane

| Endpoint | Role | Purpose |
|---|---|---|
| `POST /control/drafts` / `PUT /control/drafts/{id}` | `marketing.editor` | store a draft rule set (or catalog) |
| `POST /control/drafts/{id}/validate` | editor | every validation error with JSON path; complexity limits |
| `POST /control/drafts/{id}/simulate` | editor | **Level 3 feature** ("what would last week's orders have cost under this draft?"): reprices a window of historical orders (default: last 7 days) under the draft, using each order's saved cart and facts; returns old vs new totals, per-rule usage, budget-error rate and p95 pricing time. Runs on a separate bounded pool; a draft whose budget-error rate on the benchmark corpus exceeds 0.1 % cannot be published |
| `POST /control/drafts/{id}/publish` | `marketing.publisher` | prepare + activate (see [database.md §5](database.md#5-publish-control-plane-via-gateway)); idempotent |
| `POST /control/revocations/{rule_id}` | `marketing.emergency` | immediate withdrawal |
| `GET /control/versions`, `GET /control/versions/{v}` | editor | list and read immutable versions |
| `GET /control/audit` | `admin` | audit log |
| `POST /control/credentials`, `POST /control/credentials/{kid}/rotate`, `DELETE /control/credentials/{kid}` | `admin` | issue, rotate, revoke service tokens and signing keys ([security.md §8](security.md#8-credential-lifecycle)) |

## Operations

`GET /healthz` (process alive), `GET /readyz` (active version loaded, facts listener up), `GET /metrics` (Prometheus), `/debug/pprof/*` on the admin port only.
