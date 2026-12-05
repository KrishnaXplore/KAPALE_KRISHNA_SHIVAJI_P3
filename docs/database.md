# Database, transactions and consistency

Companion to [DESIGN.md](../DESIGN.md). PostgreSQL 16, `READ COMMITTED`, `pgx`, no ORM. Every invariant below is enforced by a **database constraint**, not only by application code.

## 1. Tables and constraints

| Table | Purpose | Constraints |
|---|---|---|
| `rule_versions` | Immutable published rule sets | PK `version_id`; `checksum` NOT NULL; `schema_version`; trigger rejects UPDATE/DELETE |
| `catalog_versions` | Immutable catalog versions | PK `catalog_version`; `checksum` NOT NULL; `timezone` NOT NULL (IANA name: the business timezone for `day_of_week`, `time_of_day` and visit months, pinned with the catalog); trigger rejects UPDATE/DELETE |
| `catalog_items` | Item attributes rules match on (ADR 0006: the client sends SKU and quantity only) | PK `(catalog_version, sku)`; `category`, `brand` NOT NULL; `tags text[]`, `attrs jsonb` (sorted name/value pairs); no UPDATE/DELETE |
| `catalog_prices` | Trusted unit prices per branch | PK `(catalog_version, branch_id, sku)`; FK `(catalog_version, sku)` → `catalog_items`; `CHECK (unit_price BETWEEN 0 AND 10000000000)` (the pricing limit, `rules.MaxMoney`); no UPDATE/DELETE |
| `active_pointer` | Durable active versions | single row: PK `id` with `CHECK (id = 1)`; FKs to `rule_versions`, `catalog_versions`; `epoch bigint` starts at 1 and a trigger requires exactly `epoch + 1` on every update (no skips, no repeats, no DELETE) |
| `publish_requests` | Idempotent publishing | PK `publish_id`; `payload_fingerprint` NOT NULL (a reused `publish_id` with a different payload is rejected); `expected_epoch` NOT NULL (the active epoch at prepare; activation requires it to still match); the rule and catalog versions it activates (a publish changing one side keeps the other's current version); state `prepared/active/failed` (trigger: only `prepared →` `active` or `failed`, request fields immutable); recorded outcome (version pair, epoch) or error |
| `promotion_ids` | ID registry across all versions | PK `rule_id`; `limit_key` NOT NULL; `first_version`, `retired_at` (set when a published version drops the rule); trigger rejects changing `limit_key` and clearing `retired_at`, so a retired ID can never return |
| `revocations` | Emergency withdrawal, version-independent | PK `rule_id`; `revoked_at`, `revoked_by`, `reason` |
| `quotes` | Write-once priced quotes | PK `quote_id`; **`UNIQUE (caller_scope, request_id)`** (the gateway derives `request_id` from the caller and its `Idempotency-Key`, so a retried quote returns the same row); `request_fingerprint` NOT NULL (normalized branch, channel, customer and ordered SKU lines; a reused key with different input is `422 idempotency_key_reused`); FK `rule_version`, `catalog_version`; `semantics_version` NOT NULL; `search_version` NOT NULL; `work_budget` NOT NULL; `status IN ('open','redeemed')`; `total >= 0`; `gross − item_discount − order_discount = total`; `redeem_by > evaluated_at`; **saved inputs** (everything pricing reads, so replay needs nothing current): branch, channel, priced lines (SKU, qty and the catalog item with its price), `evaluated_at` (normalized to the stored precision), timezone ID and the **resolved business time** pricing reads (local weekday and minute of day; local date and business month kept for audit), so a later timezone-data change cannot alter replay, customer ID, facts snapshot + revision with `facts_available` (missing facts are not empty facts), revoked rule IDs at admission; **saved outputs**: total, trace hash, allocations (JSONB, Phase 3 unit records); trigger allows only `open→redeemed` and no other change |
| `customers` | One lockable row per customer | PK `customer_id`; `revision bigint` bumped by every checkout |
| `customer_visits` | Visit counts | PK `(customer_id, business_month)`; `count >= 0` |
| `redemption_events` | Claim history: the source of customer limits | PK `event_id`; FK `order_id`; append-only; index `(customer_id, limit_key, redeemed_at)` |
| `orders`, `order_units` | Accepted quotes | `orders.quote_id` **UNIQUE** (one order per quote, whatever the idempotency key); `order_units` PK `(order_id, line, unit)`, `paid >= 0` |
| `refunds`, `refund_units` | Refunds | `refund_units` PK `(order_id, line, unit)` — a unit is refunded at most once; FK to `order_units` |
| `operations` | Idempotency | PK `(principal_id, scope, idempotency_key)`; `request_fingerprint`; `response`; `state` |
| `credentials` | Service tokens and signing keys | PK `credential_id`; `kid` UNIQUE; `service` NOT NULL (the stable identity `svc:<service>`, indexed; kept across rotation); `secret_hash` (tokens stored only as SHA-256 of a 256-bit random value); `scopes`; `expires_at` NOT NULL; `revoked_at`; `CHECK (expires_at <= created_at + interval '90 days')`, `CHECK (expires_at > created_at)`; trigger `pg_notify('credentials_changed', kid)` on every change (gateway cache) |
| `drafts`, `draft_editors` | Control-plane drafts (Phase 6) | `drafts` PK `draft_id` (`d_` + ULID); `kind IN ('rules','catalog')`; document ≤ 1 MiB stored as given; `checksum`; `created_by`. `draft_editors` PK `(draft_id, editor)`: every `POST`/`PUT` author (four-eyes) |
| `simulations` | Simulation results (Phase 6) | append-only; `(draft_id, checksum)`; carts, budget errors, result JSON; the publish gate reads the latest for the exact checksum |
| `audit_log` | Control-plane and credential actions | append-only; who, what, when, checksum |

Customer limits are trailing windows (`docs/ALGORITHM.md` §5: at most `count` claims in the last `window_hours`), so they are computed from the claim times in `redemption_events` (those with `redeemed_at` in the last 8,784 h, `rules.MaxLimitWindowHours`), not from a single summary row: a row with a count and window start cannot tell which claims are still inside a trailing window once the oldest leaves it. Phase 5 migration `0002` drops the earlier `redemptions` table and adds the index. The `customers` row is the lock that serialises claims.

## 2. Lock order (deadlock-free by construction)

Every state-changing transaction takes locks in this order and never another:

`operations` row → `customers` row → `quotes` row → revocation lock (shared) → `orders` row.

The revocation lock is a transaction-level advisory lock (`revokeLockKey`). Checkout takes it shared after the quote lock and reads the revocations under it; a revocation takes it exclusively, so it waits for in-flight checkouts and every checkout that starts after it commits sees it. Revocation takes no row lock that checkout holds, so the two cannot deadlock.

Session settings: `lock_timeout = 2s`, `statement_timeout = 5s`, `idle_in_transaction_session_timeout = 10s`. A timeout (SQLSTATE 55P03 or 57014) returns `503 retry_later` with nothing committed; a retry with the same key starts again. Exact pricing under the customer lock uses the quote's saved work budget; its deadline is 35 ms, so lock hold time is bounded.

Within one service instance, checkouts for the same customer also queue in process before taking a pooled connection (bounded like `lock_timeout`), so a burst for one customer cannot exhaust the pool that unrelated customers need. Across instances the customer row lock still serialises them.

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
 5. Read visits and claim times (`redemption_events` in the last 8,784 h) for the customer (fresh snapshot, sees all committed claims).
    Read revocations for the quote's applied rules.
 6. Reprice: pinned rule + catalog version, evaluation time = now, fresh facts, saved work budget.
    Compare total, applied rule IDs with their counts, and per-unit allocations with the quote
    (not the trace hash: it includes the evaluation time).
      different → INSERT revised quote (pinned versions; request_id redeem:<idempotency_key>); store 409 response in operations; COMMIT. (no order, claim or visit)
 7. INSERT orders (quote_id UNIQUE), order_units (paid per unit);
    INSERT redemption_events per applied rule with a customer limit (its limit_key);
    UPSERT customer_visits (+1); UPDATE customers SET revision = revision + 1;
    UPDATE quotes SET status = 'redeemed';
    store 200 response in operations (as text: returned byte for byte to retries);
    NOTIFY customer_changed, '<customer_id>:<revision>:<commit time, µs>'.
COMMIT
```

- Two branches, same customer, same second: step 2 serialises them; the second sees the first's claim in step 5 and gets a 409 with a revised price and `limit_used` in its trace.
- Same quote, different idempotency keys: step 3 serialises them; `orders.quote_id UNIQUE` is the backstop.
- An abandoned quote holds nothing: claims exist only after step 7 commits. Expiry is only the 15-minute redeem window; replay is unaffected.
- A revoked rule in a pinned quote: step 5/6 reprices without it (409, reason `revoked`).
- Revised and fresh quotes are stored under the reserved caller scope `internal:checkout`; client requests cannot use the `internal:` prefix. Their request ID is the length-prefixed (principal, scope, key) of the operation, so they never collide across operations and a retry after a lost response returns the same quote.
- `409 price_changed` names one reason: the strongest among the quoted rules that no longer apply, in the order `revoked`, `limit_used`, `facts_unavailable`, `eligibility_changed`.

## 4. Refund (`POST /orders/{id}/refunds`)

Authorise (the order's redeeming principal; Phase 6 adds `refund.any`) → operation row → `orders` row `FOR UPDATE` → validate the whole unit set (unknown, duplicate or another order's units → `400`) → **all or nothing**: if any requested unit is already in `refund_units`, store and return `409 unit_already_refunded` naming those units, and refund none of the others → otherwise INSERT `refunds` and `refund_units` with the stored `paid` amounts (Phase 3 refund arithmetic) → store response → COMMIT. The `refund_units` key rejects any overlap that slips past. Refunds never restore customer-limit claims or visits (cancellation restore is out of scope; [ADR 0002](decisions/0002-claim-at-checkout.md)).

## 5. Publish (control plane, via gateway)

1. The gateway checks the publish gate (four-eyes; a publishable simulation of this exact draft checksum), then validates and compiles the draft; INSERT `rule_versions` (or `catalog_versions`) and `publish_requests (prepared)`. The `publish_id` is derived from the publisher and its `Idempotency-Key`, so retrying returns the same result.
2. The gateway sends `POST /internal/prepare {rule_version, catalog_version}` to every replica in parallel; each loads and compiles the versions and replies with their checksums, which the gateway compares with the prepared versions. Any failure, a checksum mismatch or a 10 s timeout → `failed`; the active version is unchanged.
3. One transaction, serialised with other activations by a transaction-level advisory lock: lock the publish request and `active_pointer`; a completed matching retry returns its recorded outcome; otherwise require `expected_epoch` = the active epoch (a stale prepare is rejected and must be prepared again); recheck `promotion_ids` (retired IDs, unchanged `limit_key`), register new IDs and retire dropped ones; UPDATE `active_pointer` (version pair, epoch + 1); mark `active` with the outcome; append `audit_log`.
4. Gateway swaps its in-memory admission pointer. **This swap is the linearization point**: every quote admitted after it is stamped with the new version, every quote before it with the old one. Publication is acknowledged after the swap.
The first activation inserts the pointer at epoch 1 and needs both a rule and a catalog version; later publishes may change one side. Migrations (`p3 migrate`, `internal/postgres.Migrate`) run under a session advisory lock, one transaction per migration with its checksum recorded in `schema_migrations`; a changed applied migration is an error.

5. If the gateway crashes between 3 and 4, on restart it reads `active_pointer` before admitting anything — the durable pointer is the recovery state, so the outcome is still the new version. The gateway also polls `active_pointer` every 5 s as a backstop (one gateway is the deployed topology; with several, each would see another's publish within 5 s). Replicas follow the pointer for readiness only: a quote names its versions in the stamp and loads them by ID.

Quotes already admitted keep their stamp; a replica that lacks a stamped version loads it from `rule_versions` before pricing.

### Quote retries and the stamp

The gateway stamps each admitted quote request once with `request_id`, `rule_version`, `catalog_version`, `semantics_version`, `search_version`, `evaluated_at` and the work budget. If a replica fails or times out, the gateway resends **the same stamp** to the other replica; it never re-stamps. The gateway derives `request_id` from the authenticated caller and its `Idempotency-Key`. The quote insert uses `ON CONFLICT (caller_scope, request_id) DO NOTHING RETURNING …`; if it loses, a following `READ COMMITTED` statement reads the existing row and checks `request_fingerprint`, so a retry after a lost response returns the same quote ID, total and trace instead of creating a second quote, and a reused key with different input gets `422 idempotency_key_reused`.

## 6. Customer facts cache

- Each replica: `LISTEN customer_changed` **committed before** the initial load.
- A customer snapshot (visits for the covered months + claim times from `redemption_events` + `revision`) is read in one `REPEATABLE READ` read-only transaction. It replaces the cached object only if its revision is newer; an equal revision only adds months the entry lacks; an older one is dropped.
- **Visits are cached by business month.** A quote asks for the month of its evaluation time in its pinned catalog's timezone, so two quotes at the same instant can ask for different months. A month the entry does not cover (first use, rollover) loads on demand: coverage changes without a revision change. Months unused for 45 days are dropped at reconciliation.
- Notifications enqueue a refresh; refreshes for one customer coalesce into one load. A notification that arrives while a customer's first load is in flight is re-checked when the load lands.
- **Reconciliation** every 60 s (configurable): compare cached revisions with `customers.revision` and reload the changed customers (catches lost notifications; each is a correction).
- Listener disconnect → replica becomes unready (every lookup is unavailable) until re-listened and reconciled.
- Unknown customer facts (not loaded, load failed) are **not** "zero visits": rules needing them are rejected with `facts_unavailable`, and the quote is flagged `facts_provisional`.
- Metrics: notify lag (commit time in the payload → refreshed entry applied), snapshot age p95, reconciliation corrections (should be 0).
- Checkout never uses the cache: it reads facts from PostgreSQL under the customer lock.

Consistency claim: **authoritative at checkout, provisional while quoting.** App and till may briefly show different eligibility after a redemption; checkout never accepts a stale price.

## 7. Backup, retention and recovery

- Continuous WAL archiving plus a nightly base backup; restore drill script in `harness/chaos/restore.sh`; target RPO ≤ 5 min, RTO ≤ 30 min (measured in Phase 7: RPO = 0 rows, RTO = 1.12 s, `docs/results/phase-7/restore.txt`).
- Retention: quotes and orders 400 days (configurable) for audit and replay; rule and catalog versions referenced by retained quotes are never deleted.
- Customer IDs are pseudonymous; no names or contact data are stored in the pricing schema.
