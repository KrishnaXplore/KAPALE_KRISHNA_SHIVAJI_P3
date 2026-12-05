# Phase 5 — Concurrency, redemption and refunds

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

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

- [ ] **200-way race, limit one.** Across two service instances:
  - Exactly one promoted order commits, with one claim and one visit increment.
  - Other completed attempts receive revised quotes with `limit_used` and create no order, claim, or visit.
  - Record transient timeouts separately, then retry them with the same keys to verify the final outcomes.
- [ ] **Limit two and rolling boundary.**
  - Exactly two claims commit under concurrency.
  - Once the oldest claim expires, one slot frees while the newer claim stays within the window.
- [ ] **Shared limit key.** A family of rules sharing one `limit_key`, or a rule applied twice, records one claim per order. Quote and checkout agree on the price.
- [ ] **Same quote, two keys.**
  - Two keys redeeming the same quote concurrently create one order.
  - Matching retries return the same saved response.
  - A conflicting fingerprint returns `422`.
  - An unauthorized principal cannot retrieve the order.
- [ ] **Revised quote IDs.**
  - They stay unique across operation scopes, and a client request that uses the reserved namespace is rejected.
  - A lost response after commit returns the same revised quote on retry.
- [ ] **Expiry and revocation.**
  - A quote that expires while waiting for a lock returns a fresh quote.
  - Test both orderings of revocation and checkout on the revocation lock.
  - The original quote still replays.
- [ ] **Timeouts and deadlocks.**
  - Lock and statement timeouts leave no partial order, refund, claim, or visit.
  - Race tests, including a concurrent publish and revocation during checkout, complete without deadlocks.
- [ ] **Refunds.**
  - Concurrent overlapping refunds never refund a unit twice.
  - A mixed request containing a refunded unit and a fresh unit returns `unit_already_refunded` and leaves the fresh unit unrefunded.
  - Refund totals match stored `paid` amounts.
- [ ] **Facts cache.** Tests cover:
  - startup notifications
  - stale revisions
  - dropped notifications
  - listener restart
  - unavailable facts
  - month rollover without a revision change
  - quotes pinned to different catalog timezones
- [ ] **Constraints.** Direct SQL tests verify:
  - one order per quote
  - nonnegative unit paid amounts and visit counts
  - unique refund units
  - append-only redemption events

## Latency and execution acceptance

- [ ] **Uncontended redeem p95 below 30 ms** on representative 30-line carts, measured from transaction start through commit. Report pool wait separately and split the transaction timing into customer-row insertion, lock acquisition, repricing, and writes.
- [ ] **Under the 200-way race,** report:
  - pool wait, customer lock wait, and end-to-end p95
  - the number of `409` responses and of transient `503` responses
  - the same measurements for unrelated customers under the same load, to separate customer-row contention from shared pool or database contention
- [ ] Report how long a revocation waits for the lock under checkout load, and the resulting delay to concurrent checkouts.
- [ ] Report notification-to-refresh lag, snapshot age p95, and reconciliation corrections.
- [ ] **Benchmarks.**
  - Establish Phase 5 redeem and refund benchmarks with `ns/op`, `B/op`, and `allocs/op`.
  - Compare the unchanged quote benchmarks against `docs/results/phase-4/bench.txt` on matched fixtures and hardware, using the 20% regression threshold.
  - Mark the comparison incomplete if the runs are not comparable.
- [ ] Run `scripts/verify.sh phase-5` against PostgreSQL 16 in Docker and record any incomplete checks.

## Prompt

Implement Phase 5 using this file and the Phase 0–4 contracts. Update `docs/database.md` and `docs/ALGORITHM.md` alongside the transaction, migration, claim, and cache changes. Run the PostgreSQL correctness and concurrency tests, latency measurements, and Phase 5 verification. Record the results and limitations in `docs/PHASES.md`. The project owner commits and records the hash.

## Result

Record changed files and migrations, both redemption race outcomes, the shared-limit-key result, timeout and retry results, refund and cache checks, revocation lock wait, latency measurements, unmet targets, and the commit hash.
