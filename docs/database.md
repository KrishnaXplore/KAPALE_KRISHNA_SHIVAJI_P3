# Database, transactions and consistency

Companion to [DESIGN.md](../DESIGN.md). PostgreSQL 16, `READ COMMITTED`, `pgx`, no ORM. Every invariant below is enforced by a **database constraint**, not only by application code.

## 1. Tables and constraints

| Table | Purpose | Constraints |
|---|---|---|
| `rule_versions` | Immutable published rule sets | PK `version_id`; `checksum` NOT NULL; `schema_version`; trigger rejects UPDATE/DELETE |
| `catalog_versions`, `catalog_prices` | Immutable trusted price lists per branch | PK `catalog_version`; `(catalog_version, branch_id, sku)` PK; `unit_price >= 0`; no UPDATE/DELETE |
| `active_pointer` | Durable active versions | single row: PK `id` with `CHECK (id = 1)`; FKs to `rule_versions`, `catalog_versions`; `epoch bigint` increases on every activation |
| `publish_requests` | Idempotent publishing | PK `publish_id`; `UNIQUE (checksum, requested_by)` per request; state `prepared/active/failed` |
| `promotion_ids` | ID registry across all versions | PK `rule_id`; `limit_key` NOT NULL; `retired_at`; trigger rejects changing `limit_key` |
| `revocations` | Emergency withdrawal, version-independent | PK `rule_id`; `revoked_at`, `revoked_by`, `reason` |
| `quotes` | Write-once priced quotes | PK `quote_id`; **`request_id` UNIQUE** (gateway stamp, so a retried quote returns the same row); FK `rule_version`, `catalog_version`; `semantics_version` NOT NULL; `search_version` NOT NULL; `work_budget` NOT NULL; `status IN ('open','redeemed')`; `total >= 0`; `redeem_by`; priced cart, evaluation time, facts snapshot + revision, trace hash, allocations (JSONB); trigger allows only `open→redeemed` |
| `customers` | One lockable row per customer | PK `customer_id`; `revision bigint` bumped by every checkout |
| `customer_visits` | Visit counts | PK `(customer_id, business_month)`; `count >= 0` |
| `redemptions` | Latest claim per limit key | PK `(customer_id, limit_key)`; `count_in_window`, `window_start`, `last_redeemed_at` |
| `redemption_events` | Full claim history (audit) | PK `event_id`; FK `order_id`; append-only |
| `orders`, `order_units` | Accepted quotes | `orders.quote_id` **UNIQUE** (one order per quote, whatever the idempotency key); `order_units` PK `(order_id, line, unit)`, `paid >= 0` |
| `refunds`, `refund_units` | Refunds | `refund_units` PK `(order_id, line, unit)` — a unit is refunded at most once; FK to `order_units` |
| `operations` | Idempotency | PK `(principal_id, scope, idempotency_key)`; `request_fingerprint`; `response`; `state` |
| `credentials` | Service tokens and signing keys | PK `credential_id`; `kid` UNIQUE; `secret_hash` (tokens stored only as SHA-256 of a 256-bit random value); `scopes`; `expires_at` NOT NULL; `revoked_at`; `CHECK (expires_at <= created_at + interval '90 days')` |
| `audit_log` | Control-plane and credential actions | append-only; who, what, when, checksum |

The single-row `redemptions` record holds the **latest window state**, so a legitimate redemption after the window simply updates it; history lives in `redemption_events`.

## 2. Lock order (deadlock-free by construction)

Every state-changing transaction takes locks in this order and never another:

`operations` row → `customers` row → `quotes` row → `orders` row.

Session settings: `lock_timeout = 2s`, `statement_timeout = 5s`, `idle_in_transaction_session_timeout = 10s`. A timeout returns `503 retry_later` with nothing committed. Exact pricing under the customer lock uses the quote's saved work budget; its deadline is 35 ms, so lock hold time is bounded.

## 3. Checkout (`POST /quotes/{id}/redeem`)

```text
BEGIN (READ COMMITTED)
 1. INSERT operations (principal, 'redeem', key, fingerprint) ON CONFLICT DO NOTHING;
    SELECT … FOR UPDATE.  Committed → return stored response.  Fingerprint differs → 422.
 2. INSERT customers ON CONFLICT DO NOTHING;  SELECT … FROM customers WHERE id = $c FOR UPDATE.
 3. SELECT … FROM quotes WHERE id = $q FOR UPDATE.
      status = 'redeemed' → return the existing order (same principal) or 409 quote_already_redeemed.
      customer on quote ≠ authenticated customer → 403.
 4. now := clock_timestamp()      -- real time after the locks, not transaction start (now())
      now >= redeem_by → 409 quote_expired (with a fresh quote).
 5. Read visits and redemptions for the customer (fresh snapshot, sees all committed claims).
    Read revocations for the quote's applied rules.
 6. Reprice: pinned rule + catalog version, evaluation time = now, fresh facts, saved work budget.
    Compare total, chosen rules, units and allocations with the quote.
      different → INSERT revised quote; store 409 response in operations; COMMIT. (no order, claim or visit)
 7. INSERT orders (quote_id UNIQUE), order_units (paid per unit);
    UPSERT redemptions per applied limit_key; INSERT redemption_events;
    UPSERT customer_visits (+1); UPDATE customers SET revision = revision + 1;
    UPDATE quotes SET status = 'redeemed';
    store 200 response in operations;
    NOTIFY customer_changed, '<customer_id>:<revision>'.
COMMIT
```

- Two branches, same customer, same second: step 2 serialises them; the second sees the first's claim in step 5 and gets a 409 with a revised price and `limit_used` in its trace.
- Same quote, different idempotency keys: step 3 serialises them; `orders.quote_id UNIQUE` is the backstop.
- An abandoned quote holds nothing: claims exist only after step 7 commits. Expiry is only the 15-minute redeem window; replay is unaffected.
- A revoked rule in a pinned quote: step 5/6 reprices without it (409, reason `revoked`).

## 4. Refund (`POST /orders/{id}/refunds`)

Operation row → `orders` row `FOR UPDATE` → authorise (order's branch/channel principal or `refund.any`) → select requested units not in `refund_units` in (line, unit) order → INSERT `refunds`, `refund_units` with stored `paid` → store response → COMMIT. `refund_units` PK rejects any overlap that slips past. Refunds never restore customer-limit claims (cancellation restore is out of scope; [ADR 0002](decisions/0002-claim-at-checkout.md)).

## 5. Publish (control plane, via gateway)

1. Validate + compile + simulate the draft; INSERT `rule_versions` and `publish_requests (prepared)`. Retrying the same `publish_id` returns the same result.
2. Gateway sends *prepare(version, checksum)* to every replica; each loads and compiles, replying with the checksum. Any failure or timeout → `failed`; the active version is unchanged.
3. One transaction: UPDATE `active_pointer` (version, epoch + 1); mark `active`; append `audit_log`.
4. Gateway swaps its in-memory admission pointer. **This swap is the linearization point**: every quote admitted after it is stamped with the new version, every quote before it with the old one. Publication is acknowledged after the swap.
5. If the gateway crashes between 3 and 4, on restart it reads `active_pointer` before admitting anything — the durable pointer is the recovery state, so the outcome is still the new version.

Quotes already admitted keep their stamp; a replica that lacks a stamped version loads it from `rule_versions` before pricing.

### Quote retries and the stamp

The gateway stamps each admitted quote request once with `request_id`, `rule_version`, `catalog_version`, `semantics_version`, `search_version`, `evaluated_at` and the work budget. If a replica fails or times out, the gateway resends **the same stamp** to the other replica; it never re-stamps. The quote insert uses `ON CONFLICT (request_id) DO NOTHING RETURNING …` then reads the existing row, so a retry after a lost response returns the same quote ID, total and trace instead of creating a second quote. A client that retries `POST /quotes` with the same `Idempotency-Key` gets the same `request_id`, hence the same quote.

## 6. Customer facts cache

- Each replica: `LISTEN customer_changed` **committed before** the initial load.
- A customer snapshot (visits + claims + `revision`) is read in one `REPEATABLE READ` read-only transaction and replaces the cached object atomically, only if its revision is newer.
- Notifications enqueue a refresh; refreshes for one customer are serialised.
- **Reconciliation** every 60 s: reload customers whose `revision` changed since the last sweep (catches lost notifications).
- Listener disconnect → replica becomes unready until re-listened and reconciled.
- Unknown customer facts (not loaded, load failed) are **not** "zero visits": rules needing them are rejected with `facts_unavailable`, and the quote is flagged `facts_provisional`.
- Metrics: notify lag, snapshot age p95, reconciliation corrections (should be 0).

Consistency claim: **authoritative at checkout, provisional while quoting.** App and till may briefly show different eligibility after a redemption; checkout never accepts a stale price.

## 7. Backup, retention and recovery

- Continuous WAL archiving plus a nightly base backup; restore drill script in `harness/chaos/restore.sh`; RPO ≤ 5 min, RTO ≤ 30 min (targets, to be measured).
- Retention: quotes and orders 400 days (configurable) for audit and replay; rule and catalog versions referenced by retained quotes are never deleted.
- Customer IDs are pseudonymous; no names or contact data are stored in the pricing schema.
