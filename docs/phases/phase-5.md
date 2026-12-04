# Phase 5 — Concurrency, redemption and refunds

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

## Goal and scope

Checkout and refunds that stay correct when many requests for one customer arrive at once on different replicas, retries repeat, and quotes go stale. Checkout is authoritative: it reprices under the customer lock with fresh facts and never accepts a stale price.

Packages: `internal/checkout` (redeem, refunds), `internal/postgres` (their SQL, the facts snapshot, LISTEN), `internal/quotes` (the customer facts cache behind Phase 4's `FactsProvider`), `migrations/0002_*.sql`. Applied migrations are never edited; schema changes are new migrations.

Phase 5 takes the principal and its scope as inputs, as Phase 4 took the caller scope. Phase 6 adds HTTP, authentication, the `refund.any` permission and the gateway. **Replicas** do not exist until Phases 6–7: Phase 5 simulates two replicas as two in-process checkout services, each with its own connection pool and its own customer facts cache, against one database.

Design changes this phase owns, made in `docs/database.md` with the code: customer limits read from `redemption_events` (below, §3); the revised-quote request ID; the redeem comparison.

## Deliverables

### 1. Idempotent operations

- Every redeem and refund runs under an `operations` row keyed by `(principal_id, scope, idempotency_key)` with a fingerprint of the normalized request (`docs/database.md` §3 step 1).
- A retry after commit returns the stored response byte for byte, including 409 responses. A reused key with different input is `422 idempotency_key_reused`. A retry that arrives while the first attempt is still running waits on the row lock, then returns the first attempt's stored response.

### 2. Redeem (`docs/database.md` §3)

- Lock order exactly as `docs/database.md` §2: `operations` row → `customers` row (`INSERT … ON CONFLICT DO NOTHING`, then `SELECT … FOR UPDATE`) → `quotes` row → `orders` row. Session timeouts as in §2; a timeout is `503 retry_later` with nothing committed.
- A redeemed quote returns the existing order to the same principal (a retry under a new key) and `409 quote_already_redeemed` to anyone else. `orders.quote_id UNIQUE` is the backstop. The quote's customer must be the redeeming customer (403 otherwise).
- After the locks, take `now := clock_timestamp()` (not `now()`, the transaction start). `now >= redeem_by` is `409 quote_expired` with a fresh quote.
- **Reprice** in the same transaction: the quote's pinned rule and catalog versions, its saved priced lines and work budget, evaluation time `now` with business time resolved from the pinned catalog's timezone, facts read under the customer lock (visits, claims, revision), and the current revocations. The pricing deadline stays 35 ms, so the lock hold time is bounded.
- **Compare** the repriced result with the quote on what the customer pays: total, the set of applied rule IDs with their application counts, and the per-unit allocations. The trace hash is **not** compared: it includes the evaluation time and always differs.
- **Changed** → insert a revised quote, store a `409 price_changed` response carrying it and the reason (`limit_used`, `revoked`, `facts_changed`, `eligibility_changed`, taken from the repriced trace's rule reasons), commit. No order, claim or visit is written.
- **Unchanged** → insert `orders` and `order_units` (`paid` per unit from the quote's allocations), append one `redemption_events` row per applied rule that has a customer limit (keyed by its `limit_key`), upsert `customer_visits` +1 for the business month, bump `customers.revision`, set the quote `redeemed`, store the 200 response, `NOTIFY customer_changed, '<customer_id>:<revision>'`, commit.
- **Revised and fresh quotes:**
  - A revised quote (price changed) keeps the pinned versions of the quote being redeemed.
  - A fresh quote (expired) uses the active versions.
  - Both are ordinary write-once quotes. They are stored under the redeeming principal's caller scope with request ID `redeem:<idempotency_key>`, so a retried redeem returns the same revised quote rather than creating another.
- Anonymous quotes (no customer) skip the customer lock, facts, claims and visits; everything else is the same.

### 3. Customer limits from claim history (design change)

`docs/ALGORITHM.md` §5 defines a customer limit as at most `count` redemptions in the trailing `window_hours`, which needs every redemption time in the window (`rules.CustomerFacts.Redemptions`). The single-row `redemptions` table (count and window start) cannot answer that for `count > 1` once the oldest claim leaves the window. So:

- Migration `0002` drops `redemptions` and adds an index on `redemption_events (customer_id, limit_key, redeemed_at)`.
- Facts read the customer's `redemption_events` with `redeemed_at > now − 8784 h` (`rules.MaxLimitWindowHours`); pricing applies each rule's own window.
- The `customers` row remains the lock that serialises all claims for one customer.
- Update `docs/database.md` §1, §3 and §6 to match.

### 4. Customer facts cache

Phase 4's `quotes.FactsProvider` gets its real implementation. It is a per-replica cache of `{visits this month, segments, claims, revision}`, following `docs/database.md` §6:

- A dedicated `LISTEN customer_changed` connection, outside the pool, is committed **before** the initial load.
- Each snapshot is read in one `REPEATABLE READ` read-only transaction and replaces the cached entry only if its revision is newer.
- Notifications enqueue a refresh; refreshes for one customer are serialised.
- A reconciliation sweep runs every 60 s. It compares the cached revisions with `customers.revision` and reloads the customers whose revision changed. The interval is configurable for tests.
- Losing the listener marks the cache unready until it has listened again and reconciled.
- A customer whose facts are not loaded, or whose load failed, returns "unavailable" (`facts_unavailable`), never empty facts.
- Visits this month use the business month in the active catalog's timezone.
- Checkout never reads this cache.

### 5. Refunds (`docs/database.md` §4)

- `operations` row → `orders` row `FOR UPDATE` → select the requested units not already in `refund_units`, in `(line, unit)` order → insert `refunds` and `refund_units` with the stored `paid` → store the response → commit.
- The `refund_units` primary key rejects any overlap that slips through.
- Amounts come from `order_units.paid` only, so the sum of refunds never exceeds what was paid (Phase 3, M5).
- Refunds never restore customer-limit claims (ADR 0002).
- Authorisation is checked in Phase 6. Phase 5 records the principal.

## Correctness acceptance

- [ ] **200-way race.**
  - Setup: one customer, 200 open quotes, each applying one rule with `customer_limit {count: 1, window_hours: 720}`. All 200 are redeemed concurrently, split across the two simulated replicas.
  - Expected: exactly one order includes the limited promotion, with exactly one `redemption_events` row. Every other caller gets `409 price_changed` with `limit_used` in the revised quote's trace, and nothing else is written for them.
  - Repeat the run with `count: 2` to check the trailing window.
- [ ] One quote redeemed under two idempotency keys concurrently → one order. The same principal gets the order on both requests; another principal gets `quote_already_redeemed`.
- [ ] Retries return the stored response (200 and 409 alike, the same revised quote ID). A reused key with different input → `422`.
- [ ] Expiry is checked with `clock_timestamp()` after the locks. Test this with a quote whose `redeem_by` passes while the request waits on the customer lock.
- [ ] Trailing window: a claim at `t` blocks until exactly `t + window_hours`, for `count` 1 and 2, including across a business-month boundary for the visit count.
- [ ] A rule revoked after quoting → `409 price_changed` with reason `revoked`. Replaying the original quote is unchanged (Phase 4 replay).
- [ ] Lock order: a test asserts the statement order for redeem and refund. No deadlock occurs in the race tests, which run with `deadlock_timeout` logging on. A test also triggers `lock_timeout` and `statement_timeout` and checks for `retry_later` with nothing committed.
- [ ] Overlapping concurrent refunds (same units, different keys) never refund a unit twice. Refund totals equal the sum of `paid` for the refunded units.
- [ ] **Facts cache:**
  - LISTEN is committed before the initial load: a change committed during the initial load is not lost.
  - Snapshots only move forward: an older revision never replaces a newer one.
  - **Dropped NOTIFY:** a notification suppressed in the test is corrected by reconciliation within one sweep.
  - A listener disconnect makes the cache unready until it reconnects and reconciles.
  - Unknown customers return unavailable, never zero visits.
- [ ] Constraint tests (Phase 4 style) for every table this phase writes: `orders.quote_id UNIQUE`, `order_units.paid >= 0`, `refund_units` once per unit, append-only `redemption_events`, `customer_visits.count >= 0`.

## Latency and execution acceptance

- [ ] **Redeem p95 < 30 ms uncontended:** distinct customers, representative 30-line carts, measured from the start of the transaction to the commit. Report repricing time, lock wait and write time separately.
- [ ] **Under the 200-way race,** report lock-wait p50/p95/max on the customer row (time around its `SELECT … FOR UPDATE`) and the end-to-end p95.
- [ ] **Unrelated customers do not wait on each other:** with the race running, a matched stream of redeems for other customers keeps its uncontended p95 and its lock wait below 1 ms.
- [ ] Report facts-cache notify lag and snapshot age p95, and reconciliation corrections (0 when no notification is dropped).
- [ ] `ns/op`, `B/op` and `allocs/op` for redeem and refund benchmarks. Compare with `docs/results/phase-4/bench.txt` using the 20% regression threshold; mark the comparison incomplete if the runs are not comparable.
- [ ] `scripts/verify.sh phase-5` passes against PostgreSQL 16 in Docker; database unavailability fails it.

## Prompt

Implement Phase 5 using this file and the Phase 0–4 contracts. Run the redeem, race, refund, facts-cache and constraint tests against PostgreSQL 16, the latency measurements and `scripts/verify.sh phase-5`. Update `docs/database.md` with the design changes and `docs/PHASES.md` with the observed results and any incomplete checks. The project owner commits and records the hash.

## Result

Record:

- changed files and migrations
- race outcomes for counts 1 and 2
- retry and refund results
- facts-cache tests and metrics
- redeem latency split into repricing, lock wait and write, uncontended and under the race
- isolation between unrelated customers
- benchmark comparisons
- unmet targets
- the commit hash
