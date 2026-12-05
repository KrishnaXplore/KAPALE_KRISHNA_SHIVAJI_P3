# Phase 5 — Concurrency, redemption and refunds

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ |
| Result / commit | 200-way races exact (1 and 2 claims); uncontended redeem p95 11.0 ms · commit: owner |

## Goal and scope

Make checkout and refunds correct under concurrent requests, stale quotes, and retries. Checkout revalidates the accepted price using authoritative PostgreSQL facts.

Implement the workflows in `internal/checkout`, SQL in `internal/postgres`, and the quote facts cache behind `internal/quotes.FactsProvider`. Add schema changes through new `migrations/0002_*.sql` files. Preserve applied migrations.

Phase 5 receives the principal and scope as trusted inputs. Phase 6 supplies HTTP and authentication. Test two independent service instances with separate database pools and caches against the same PostgreSQL database. Repeat the concurrency check through deployed replicas in the integration phases.

Design changes this phase owns, made with the code:
- In `docs/database.md`:
  - §1 and §3: rolling claims from `redemption_events`.
  - §2: the lock order, with the revocation lock.
  - §4: all-or-nothing refunds.
  - §6: month-keyed visit cache.
- In `docs/ALGORITHM.md` §5: one claim per `limit_key` per order.
- In `internal/quotes`: the reserved internal quote namespace.

## 1. Idempotent operations

- Key operations by `(principal_id, scope, idempotency_key)` and store a fingerprint of the normalized request.
- Return the original stored response for a matching committed retry, including a `409` response and its revised quote. Reject a reused key with different input as `422 idempotency_key_reused`.
- A concurrent matching retry waits on the operation row. If the first attempt rolls back, the retry can perform the operation. If it commits, the retry receives the stored outcome.
- On a lock or statement timeout, roll back and return `503 retry_later`. A pricing budget failure also rolls back and returns the documented search error (`503 search_budget_exceeded`). The caller can retry a transient failure with the same key.

## 2. Redeem transaction

- Verify caller scope and quote ownership before returning an existing order or other quote details.
- **Lock order:** operation → customer → quote → revocation lock (shared, §3) → order when needed. Create a missing customer row with `INSERT … ON CONFLICT DO NOTHING`, then lock it in a subsequent statement. Record this order in `docs/database.md` §2.
- A redeemed quote returns the existing order to its authorized redeeming principal, even when retried with a new key. `UNIQUE orders.quote_id` enforces one order per quote.
- Read `clock_timestamp()` after acquiring the required locks. Treat `now >= redeem_by` as expired. Return `409 quote_expired` with a fresh quote using a coherent active version pair.
- For a live quote, reprice its saved priced lines using the pinned rule, catalog, semantics, and search versions. Use the recorded work budget and the configured checkout deadline. Read current visits and claims from PostgreSQL under the customer lock, resolve business time using the pinned catalog timezone, and read authoritative revocations while holding the revocation lock.
- Compare the total, applied rule IDs and counts, and per-unit allocations with the accepted quote. The trace can change when evaluation time or facts change. Use the financial result and allocations for the checkout decision.
- **Price changed:** Store a revised quote using the original pinned versions. Store and return `409 price_changed` with the documented reason, such as `limit_used` or `revoked`. Commit the revised quote and operation outcome together. Leave orders, claims, and visits untouched.
- **Price unchanged:** In one transaction:
  - insert the order and its unit paid amounts
  - record claims (§3)
  - increment the committed-order visit count
  - update the customer revision
  - mark the quote redeemed
  - store the successful response
  - emit `NOTIFY customer_changed`
- **Revised and fresh quotes:**
  - Link them to the operation's full identity in a reserved internal namespace (a reserved caller-scope prefix), so matching retries return the same replacement quote.
  - `quotes.Service.Create` rejects that prefix on client requests. A client request ID therefore cannot collide with an internal quote, and a test covers this.
- An abandoned quote consumes no offer. Anonymous checkout uses its authorized quote scope and applies the documented eligibility rules for carts without customer facts.

## 3. Revocation and rolling claims

- **Revocation lock.**
  - Checkout takes a transaction-level **shared** advisory lock on one fixed revocation key, then reads `revocations`.
  - Revocation takes the same key **exclusively**, then writes the revocation.
  - If revocation commits first, checkout sees it and reprices without the rule. If checkout holds the lock first, it commits before the revocation proceeds. Once a revocation returns, no new order uses the rule.
  - Publishing does not take this lock, because checkout prices with the quote's pinned versions.
  - Revocation therefore waits for in-flight checkouts and briefly delays new ones, bounded by `lock_timeout`. Measure this delay.
  - Historical replay uses the original stored snapshot.
- **Claims.**
  - An order records **at most one claim per `limit_key`**, for every applied rule whose policy has a customer limit. This holds however many times the rule applied (`repeat.max`), and however many rules sharing that `limit_key` applied (a family, `docs/security.md` §5).
  - Pricing's limit check and checkout therefore agree on the winning combination; checkout never rejects the optimizer's own result.
  - Record this rule in `docs/ALGORITHM.md` §5, and add a golden cart where a family with one shared key applies twice in one cart.
- Read rolling customer limits from append-only `redemption_events`, keyed by customer and stable `limit_key`. Index `(customer_id, limit_key, redeemed_at)` and measure the history query against the expected workload.
- Read the history needed for the longest supported window of **8,784 hours** (`rules.MaxLimitWindowHours`). Count events strictly newer than `now − window`. A claim at the cutoff has aged out.
- Keep the customer lock through the claim write and commit.
- Replace the legacy summary table (`redemptions`) through a new migration after confirming that the append-only events preserve the authoritative claim history. Update `docs/database.md` to reflect the change.

## 4. Customer facts cache

- Each quote replica maintains its own cache. Commit a dedicated `LISTEN customer_changed` subscription before loading the initial snapshot.
- Load each snapshot from the primary in one read-only `REPEATABLE READ` transaction. Apply updates in revision order and coalesce refreshes for the same customer.
- Cache visit counts **by business month**. Select the count using the quote's pinned catalog timezone and evaluation time.
- Month coverage can change without a customer revision change. Refresh coverage at month rollover. An equal-revision snapshot may add a newly loaded month, but never overwrites newer data.
- Reconcile every **60 seconds** by default, with a configurable interval for tests. Correct missed notifications and refresh month coverage.
- Mark the cache unready when the listener disconnects. Restore readiness after resubscription and reconciliation.
- Return `facts_unavailable` for unknown, failed, or unloaded facts. Distinguish unavailable facts from a known zero count. Checkout reads PostgreSQL directly.

## 5. Refund transaction

- Check the principal's access to the order and lock the operation, then the order.
- Validate the entire requested unit set. Reject duplicate or unknown unit IDs and IDs belonging to another order.
- **All or nothing.** If any requested unit has already been refunded, return `409 unit_already_refunded`, naming those units and storing the response on the operation. None of the other requested units are refunded. This replaces the partial behaviour in `docs/database.md` §4; update that section.
- Sum the selected units' stored `paid` amounts using Phase 3 refund arithmetic. Insert the refund, unit records, and stored response in one transaction.
- Enforce at-most-once refunding with the unique order-and-unit key. A refund leaves visits and customer-limit claims unchanged.

## Correctness acceptance

- [x] **200-way race, limit one.** Across two service instances:
  - Exactly one promoted order commits, with one claim and one visit increment.
  - Other completed attempts receive revised quotes with `limit_used` and create no order, claim, or visit.
  - Record transient timeouts separately, then retry them with the same keys to verify the final outcomes.
- [x] **Limit two and rolling boundary.**
  - Exactly two claims commit under concurrency.
  - Once the oldest claim expires, one slot frees while the newer claim stays within the window.
- [x] **Shared limit key.** A family of rules sharing one `limit_key`, or a rule applied twice, records one claim per order. Quote and checkout agree on the price.
- [x] **Same quote, two keys.**
  - Two keys redeeming the same quote concurrently create one order.
  - Matching retries return the same saved response.
  - A conflicting fingerprint returns `422`.
  - An unauthorized principal cannot retrieve the order.
- [x] **Revised quote IDs.**
  - They stay unique across operation scopes, and a client request that uses the reserved namespace is rejected.
  - A lost response after commit returns the same revised quote on retry.
- [x] **Expiry and revocation.**
  - A quote that expires while waiting for a lock returns a fresh quote.
  - Test both orderings of revocation and checkout on the revocation lock.
  - The original quote still replays.
- [x] **Timeouts and deadlocks.**
  - Lock and statement timeouts leave no partial order, refund, claim, or visit.
  - Race tests, including a concurrent publish and revocation during checkout, complete without deadlocks.
- [x] **Refunds.**
  - Concurrent overlapping refunds never refund a unit twice.
  - A mixed request containing a refunded unit and a fresh unit returns `unit_already_refunded` and leaves the fresh unit unrefunded.
  - Refund totals match stored `paid` amounts.
- [x] **Facts cache.** Tests cover:
  - startup notifications
  - stale revisions
  - dropped notifications
  - listener restart
  - unavailable facts
  - month rollover without a revision change
  - quotes pinned to different catalog timezones
- [x] **Constraints.** Direct SQL tests verify:
  - one order per quote
  - nonnegative unit paid amounts and visit counts
  - unique refund units
  - append-only redemption events

## Latency and execution acceptance

- [x] **Uncontended redeem p95 below 30 ms** on representative 30-line carts, measured from transaction start through commit. Report pool wait separately and split the transaction timing into customer-row insertion, lock acquisition, repricing, and writes.
- [x] **Under the 200-way race,** report:
  - pool wait, customer lock wait, and end-to-end p95
  - the number of `409` responses and of transient `503` responses
  - the same measurements for unrelated customers under the same load, to separate customer-row contention from shared pool or database contention
- [x] Report how long a revocation waits for the lock under checkout load, and the resulting delay to concurrent checkouts.
- [x] Report notification-to-refresh lag, snapshot age p95, and reconciliation corrections.
- [x] **Benchmarks.**
  - Establish Phase 5 redeem and refund benchmarks with `ns/op`, `B/op`, and `allocs/op`.
  - Compare the unchanged quote benchmarks against `docs/results/phase-4/bench.txt` on matched fixtures and hardware, using the 20% regression threshold.
  - Mark the comparison incomplete if the runs are not comparable.
- [x] Run `scripts/verify.sh phase-5` against PostgreSQL 16 in Docker and record any incomplete checks.

## Prompt

Implement Phase 5 using this file and the Phase 0–4 contracts. Update `docs/database.md` and `docs/ALGORITHM.md` alongside the transaction, migration, claim, and cache changes. Run the PostgreSQL correctness and concurrency tests, latency measurements, and Phase 5 verification. Record the results and limitations in `docs/PHASES.md`. The project owner commits and records the hash.

## Result

Verification: `scripts/verify.sh phase-5` (Apple M4, 10 cores, Go 1.27.4 toolchain with the `go 1.23` directive, PostgreSQL 16.16 in Docker). Raw output: `docs/results/phase-5/`.

- **Files.**
  - New: `migrations/0002_checkout.sql`, `internal/checkout` (`checkout.go`, `gate.go` and tests), `internal/postgres/checkout.go`, `internal/quotes/facts.go`, `scripts/bench.sh`, golden carts `limit-shared-key-cutoff.json` and `limit-shared-key-used.json`.
  - Changed: `internal/quotes/quote.go` (`Draft`, `Reprice`, `build`; month-aware `FactsProvider`; applied rules stored; reserved `internal:` scope), `internal/postgres` (`quotes.go`, `db.go` `OpenWith`, `publish.go` revoke under the lock), `internal/pricing/golden_test.go` (`claims`), `harness/quoteload`, `scripts/verify.sh`, `docs/database.md` §2–§4 and §6, `docs/ALGORITHM.md` (claim rule).
- **Migration 0002.**
  - Drops the empty `redemptions` summary; it refuses if the table has rows.
  - One claim per `(order_id, limit_key)`, plus a history index.
  - `customers.segments`, `orders.principal_id`/`redeemed_at`, `refunds.principal_id`, `quotes.applied`.
  - Orders, order units, refunds and refund units are write-once.
  - `operations.response` is text, so retries are byte-identical.
- **Races** (two instances with separate pools, a publish and a revocation during the race, 40 unrelated customers):
  - Limit 1: 1 order, 1 claim, 1 visit, revision 1; 199 got `409 price_changed`/`limit_used`.
  - Limit 2: exactly 2 claims; 198 got `limit_used`.
  - 0 transient `503`s, no deadlocks.
- **Rolling window.** With the oldest claim moved 1 s past 720 h, one slot freed and the next redeem after it was refused.
- **Shared limit key.** Two applications of LIM1 plus FAM-A and FAM-B (key FAM) gave two claims, with FAM recorded under its smallest rule ID. Golden carts: a claim exactly at the cutoff has aged out; one 1 s inside the window blocks the whole family.
- **Same quote, two keys** (two instances): one order, and both requests receive it.
  - Retries are byte-identical.
  - A reused key with another quote → `ErrKeyReused` (422).
  - Another principal gets `quote_already_redeemed` without order details; wrong scope or customer → forbidden; a missing quote → not found.
- **Revised quote IDs.**
  - Stored under `internal:checkout`, with request ID = length-prefixed (principal, scope, key).
  - A retry returns the same revised quote; the same key under another principal gets its own.
  - A client `Create` with the `internal:` prefix → `ErrReservedScope`.
- **Expiry and revocation.**
  - A quote that expired while waiting on the customer lock got `quote_expired` with a fresh quote at the active versions; no order; the original still replays.
  - Revocation before checkout → `price_changed`/`revoked`.
  - A checkout holding the lock delayed a revocation for the full hold (≥ 200 ms).
- **Timeouts.** A lock timeout and a statement timeout each return `ErrRetryLater` with no order, operation or claim written; the same key then succeeds.
- **Refunds.**
  - All or nothing; a mixed request returns `unit_already_refunded` naming only the refunded unit, and the fresh unit stays unrefunded.
  - Unknown, duplicate and empty unit sets → invalid units.
  - Wrong principal and missing order are rejected.
  - Refunds sum to the order total.
  - 6 concurrent overlapping refunds over two instances: no unit refunded twice.
- **Facts cache** (passes 3× under `-race`):
  - startup change during the first load
  - stale revision dropped, and an equal revision adds a month only
  - dropped notification corrected by reconciliation
  - listener killed server-side (`pg_terminate_backend`): unready, then recovered with the change
  - load timeout → unavailable (not zero); unknown customer → known zero
  - month rollover with no revision change
  - London vs Tokyo catalogs at 23:30 UTC on 31 Jan read January and February
- **Constraints.** 12 direct SQL cases on the new tables:
  - one order per quote
  - non-negative paid amounts and visits
  - unit refunded once; refund unit of another order
  - one claim per key per order
  - append-only claims; immutable orders, units and refunds
  - empty principal

**Measurements** (no race detector; `checkout.txt`):

| Measure | Result |
|---|---|
| Uncontended redeem, 300 representative 30-line carts, transaction start → commit | p50 5.1 ms, **p95 11.0 ms** (target < 30 ms) |
| Pool wait (reported separately) | p95 1 µs |
| Customer insert | p95 0.26 ms |
| Locks (operation, customer, quote, revocation) | p95 2.0 ms |
| Facts read + repricing | p95 2.1 ms |
| Writes through commit | p95 4.5 ms |
| Race, limit 1: contended customer, in-process queue | p95 577 ms |
| Race, limit 1: contended customer, database lock wait | p95 2.6 ms |
| Race, limit 1: contended customer, pool wait | p95 2 µs |
| Race, limit 1: contended customer, end to end | p95 620 ms |
| Race, limit 1: unrelated customers, lock wait | p95 1.7 ms |
| Race, limit 1: unrelated customers, pool wait | p95 47 ms |
| Race, limit 1: unrelated customers, end to end | p95 89 ms |
| Race, limit 2: contended customer, end to end | p95 1.20 s |
| Race, limit 2: unrelated customers, end to end | p95 179 ms |
| Revocation waiting for in-flight checkouts | 2.4 ms (limit 1), 4.0 ms (limit 2) |
| Delay a revocation causes to checkouts (shared lock wait) | p95 1.3 ms and 4.7 ms |
| Facts cache, 100 customers redeemed on another instance: notify → refresh lag | p50 106 ms, p95 165 ms |
| Facts cache: snapshot age at lookup | p95 339 ms |
| Facts cache: reconciliation corrections | 0 |

- **Benchmarks** (count 6; `scripts/bench.sh`: packages in parallel, then any flagged or new package rerun alone):
  - `Redeem/representative` 5.72 ms, 454 KiB, 7,473 allocs
  - `Redeem/limit_used` 3.00 ms, 56 KiB, 626 allocs
  - `Refund` (30-line order) 3.29 ms, 87 KiB, 604 allocs
  - Against the baseline: no regression over 20%. Eight `internal/rules` benchmarks were flagged under contention (+22–72%) and cleared when rerun alone.
  - Against `docs/results/phase-4/bench.txt` (`compare-phase-4.txt`), on matched fixtures and the same machine: no regression over 20%. Geomeans moved between −15% and +0.3%.
- **Quote load:** write-total p95 3.4–3.8 ms at 198 stored/s across 4 runs, 0 errors.
- **Fuzz:** `FuzzDecode` and `FuzzCompile` 60 s each, clean.
- **Tests:** 106 top-level tests pass under `-race`; `gofmt`, vet and the schema check pass.

**Limitations and incomplete checks:**
- The verification ran as two invocations: the `verify.sh` run (checks, race tests, checkout measurements, quote load, fuzz) was stopped during its sequential benchmark step. The benchmarks were then produced by `scripts/bench.sh` against the local PostgreSQL 16 test server instead of the throwaway container, plus quiet reruns of `catalog`, `checkout`, `pricing` and `quotes`. A single uninterrupted `verify.sh phase-5` run has not been recorded.
- **Contended latency is in-process queueing.** Same-customer checkouts queue in process (`gate.go`), so the contended customer's end-to-end time is the queue, by design (one checkout per customer at a time). Before the gate, a 200-request burst for one customer held the connection pool and unrelated customers waited up to ~860 ms; with it, unrelated customers' p95 is 89–179 ms, the remainder being shared pool and database load from the burst.
- **Cache refreshes are serial**, so a burst of 100 changes shows notify lag p95 165 ms. Correctness is unaffected: checkout reads PostgreSQL.
- **The dense and adversarial pricing specs** exceed the default search budget on every cart at quote time, so they cannot reach checkout. The adversarial checkout case benchmarked is the losing redeem (`limit_used`).
- **The uncontended latency gate is skipped under `-race`**; `verify.sh` runs it in a separate non-race step.
- **Unmet targets:** none.
