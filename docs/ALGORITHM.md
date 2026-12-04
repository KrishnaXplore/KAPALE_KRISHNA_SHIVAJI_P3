# Appendix A — Rule semantics, search, money, concurrency and verification

Appendix to [`DESIGN.md`](../DESIGN.md). The engine returns the lowest valid total for a fixed cart, rule-set version, `evaluated_at` and customer facts. It also returns the per-rule, per-unit allocations needed for replay and refunds.

## 1. Versioned promotion rules

A published rule set is immutable. Marketing publishes new JSON for the supported rule types at runtime. Each promotion has a **stable ID**, so editing its terms in a later version doesn't reset customers' redemption history.

```json
{ "id": "two-shirts-free-cap", "type": "bxgy",
  "buy": {"category": "shirts", "qty": 2}, "get": {"sku": "cap", "qty": 1},
  "priority": 10, "exclusivity_group": "apparel", "stackable": false,
  "window": {"from": "2026-08-01T00:00:00Z", "to": "2026-08-31T23:59:59Z"},
  "branches": ["*"], "channels": ["app", "till"], "limit": {"per_customer_days": 30} }
```

| Rule | Semantics |
|---|---|
| `percent_off`, `amount_off` | Per selected unit, scoped to an SKU or category; optional `min_qty`. The saving is capped at the eligible price. |
| `bxgy` | Qualifying (`buy`) and rewarded (`get`) units are distinct. The cheapest eligible reward units are free; equal prices are resolved by canonical unit order. |
| `bundle` | Fixed price for a matching set of components. Saving = component total − bundle price, floored at 0. |
| `order_threshold` | Fixed or percent off the order when the subtotal *after item discounts* meets the threshold. |
| `nth_visit` | Discount on the Nth completed order in a business-calendar month (chain time zone, default UTC). A quote qualifies provisionally when the recorded count is N−1; checkout re-checks it. |
| `limit.per_customer_days` | Same customer and promotion, across branches. The value is 30; a committed claim lasts **720 elapsed hours**. |

Windows, branch and channel filters, and exclusivity groups are data. The same context and the same eligible offers give the same result at the app and the till; a branch-specific offer may legitimately differ.

**Publish-time validation.** The whole version is rejected, with every error listed, if any rule has:
- an unknown type or field, or a duplicate ID
- a percentage outside (0, 100] or an amount ≤ 0
- `buy.qty` or `get.qty` below 1
- a bundle priced at or above the sum of its components
- a window where `from` ≥ `to`

### Stacking and arithmetic

1. **Non-stackable item applications** claim their qualifying and rewarded units. No unit can be claimed by two of them. Repeat applications of one rule use distinct units.
2. **Stackable item applications** may share units with other rules, subject to eligibility and exclusivity. They apply to the remaining unit prices in a stable order.
3. **Order rules** use no units. Thresholds are tested, and nominal percentages computed, on the subtotal after item discounts and before order discounts. Chosen order discounts apply in a stable order, and each *actual* saving is capped at the amount still payable. Order offers compete only through explicit exclusivity groups.
4. **Exclusivity:** a group allows one *distinct* rule. Repeating an allowed rule doesn't use up another slot.

**Arithmetic.**
- Percentages are stored as integer basis points.
- A saving is `floor(base × bp / 10000)`, with overflow-checked 64-bit multiplication.
- No unit and no cart pays below zero.
- Priority never beats a lower total; it only breaks ties.

## 2. Compile

At publish, and at replica boot for every retained version, the rules compile into an immutable `CompiledRuleSet`:
- `sku → []rule` and `category → []rule` indexes, covering both buy and get selectors
- a list of cart-wide rules
- exclusivity-group bitsets
- a stable rule order

Candidate lookup may reject a rule early only when that failure doesn't depend on later choices. A post-item spend threshold, for example, is tested at each branch against that branch's actual subtotal.

## 3. Exact search

**Unit classes.**
- Cart units collapse into classes `(sku, unit_price)`, each with a stable unit ID.
- A branch chooses *how many* units of each class an application takes. Every feasible class-count assignment is kept, so no local choice can hide a better cart-wide combination.
- Symmetric duplicates (which of several identical units) are never explored.
- For buy-X-get-Y, the reward units must be the cheapest left in the reward pool after the other selected uses, and a qualifying unit can never be its own reward.

**Branching.**
- The search starts from a valid greedy result.
- It branches over include or skip for each candidate rule. Item rules come first, with their class-count assignments; an included rule must apply at least once. Order rules come last, evaluated on the resulting item subtotal.
- Exclusivity is checked across item and order rules.
- Each complete branch is scored by its real integer total and its trace.
- Decomposition, dominance and memoization are deferred until there is evidence that they preserve full pricing and tie semantics.

**Bound** (a lower bound on the final price = cart total − an upper bound on savings). The savings bound is the sum of:
- savings already fixed in this state
- for each still-unclaimed unit, the largest non-stackable item saving any open rule could credit to it. Each unit is counted once: a bxgy saving is credited to its reward unit, and a bundle saving is split as `saving × unit_price / bundle_sum`, rounded up.
- the safe maxima of **all** open stackable item rules
- the safe maxima of **all** order rules that could still apply, with thresholds assumed met

**Why the bound is safe:**
- For a percentage, the gross eligible base is a ceiling, because bases only shrink as discounts apply.
- A fixed amount is capped by its gross eligible capacity.
- Counting mutually incompatible offers together only loosens the bound.
- Sums are capped at the cart total.
- An observed saving is never used as a maximum.
- Example: stackable $10 and $15 order offers can save $25, so a bound of $15 could prune the winner.

**Pruning:** a branch is cut only when its lower bound is **strictly higher** than the incumbent total. A complete answer that ties the incumbent is compared by the full tie order, and the winner becomes the incumbent. Without this, the greedy starting answer would win every tie.

**Tie order** (a total order over complete answers):
1. Lowest total.
2. Applied rules, sorted by (priority desc, id asc), compared element by element. If one list is a prefix of the other, the shorter list wins.
3. Canonical (rule, line, unit) assignments.

Canonical ordering is used everywhere, including equal-price units and rejection reasons. Go map iteration is never used for ordering.

**Guards.**
- New quotes have a 35 ms calculation guard (candidates, search and evaluation) and a 200k-node guard. Exhausting either before the optimum is proven returns `503 search_budget_exceeded`. The greedy result never becomes a successful fallback.
- Replay uses the same inputs and the same algorithm, with the same deterministic node budget and a separate 2 s deadline.
- The guards are operational controls. The performance claim comes from the benchmark.

**Expected panel question:** "Why a 503 and not a flagged greedy price?" **Answer:** the brief requires the lowest valid total, and a silent over-charge is exactly the till-vs-app complaint it describes. Budget failures are counted and reported.

## 4. Trace

```json
{ "version": 12, "subtotal": 5000, "discount": 1600, "total": 3400,
  "applied":  [{"rule": "Y", "units": ["shirt#1", "shirt#2"], "saving": 1600}],
  "rejected": [{"rule": "X", "reason": "worse_total"}],
  "lines":    [{"line": 1, "sku": "shirt", "qty": 2, "allocations": [{"rule": "Y", "amount": 1600}]}] }
```

- **Reasons** separate eligibility failures from losing options:
  - eligibility failures: `threshold_not_met`, `min_qty_not_met`, `outside_window`, `not_eligible`, `limit_used`, `nth_visit_mismatch`
  - losing options: `worse_total`, `exclusive_with:<rule>`, `not_stackable`
- **Units** are named `sku#n`, numbered per SKU in line order.
- Facts used in the trace are persisted, so replay can regenerate it.
- Quote ID, replica ID, timings and node counts sit **outside** the trace and its hash.

## 5. Allocation and refunds

For every applied rule, in stable order:
1. Cap the actual saving at the eligible amount remaining. Item savings go to their units. A bundle saving is split across its units proportionally.
2. Split an order saving across the **remaining line balances**: floors first, then leftover cents by largest remainder, ties to the last eligible line in original line order.
3. Split each line's share across its units against their remaining balances in the same way, with a stable unit tie order. Subtract from the balances before the next rule.
4. Persist per-rule, per-unit amounts. Assert Σ = total discount, and that no unit's allocations exceed its price. A zero saving produces no allocation.

**Why no unit is over-discounted:** each exact share is at most its capacity. A unit gets the extra cent only if its remainder is positive, so floor + 1 ≤ capacity. Example: two 1¢ order discounts on two 1¢ lines give 1¢ to each line.

**Brief's example:** three $10 lines with a $10 order discount give **333 / 333 / 334**. Returning the last line refunds **666**.

**Quantity refunds** pick specific remaining unit IDs in stable order and use their recorded paid amounts. `refund_units` PK `(order, line, unit)` stops a unit being reused. A retry with the same key and fingerprint returns the stored result; the same key with a different body is rejected.

## 6. Checkout transaction (SQL)

```sql
BEGIN;
-- 1. serialize this customer's checkouts for the month (always the first lock)
INSERT INTO customer_visits VALUES ($cust, $month, 0)
ON CONFLICT (customer_id, month) DO UPDATE SET count = customer_visits.count
RETURNING count;                                   -- authoritative visit count
-- 2. re-price under the quote's version with authoritative facts; if the decision changes → ROLLBACK
-- 3. claim each limited promotion, in promotion-ID order
INSERT INTO redemptions VALUES ($cust, $promo, $now, $order)
ON CONFLICT (customer_id, promo_id) DO UPDATE SET last_redeemed_at = $now, order_id = $order
  WHERE redemptions.last_redeemed_at <= $now - interval '720 hours'
RETURNING order_id;                                -- no row ⇒ unavailable → ROLLBACK
-- 4. commit the decision
INSERT INTO orders (...) VALUES (...);             -- UNIQUE(quote_id), UNIQUE(idempotency_key)
UPDATE customer_visits SET count = count + 1 WHERE customer_id = $cust AND month = $month;
NOTIFY facts_changed, '<customer_id>';             -- delivered only on COMMIT
COMMIT;
```

- The conditional upsert also covers a first-ever claim, where `SELECT … FOR UPDATE` would lock nothing.
- `720 hours` is fixed elapsed time. `'30 days'` would be calendar days, which shift across daylight-saving changes.
- **On rollback:** a second transaction stores a revised quote built from the original version, fresh facts and a new `evaluated_at`. Its trace may show `limit_used` or `outside_window`. The response is 409.

## 7. Full chaos matrix

| Injected failure | Handling | Invariant checked |
|---|---|---|
| Replica killed mid-load | Gateway retries on the other ready replica, keeping version and time | load report: achieved rps, errors, p95 |
| Replica killed during `prepare` | Publish aborts; old version stays active | no quote with an unactivated version |
| Replica restarts | `LISTEN` → load versions and snapshot → `/ready` | no missed commit; replay matches |
| `LISTEN` dropped | Leave `/ready`, re-subscribe, reload | facts never regress |
| Concurrent publishes | Serialized by the gateway | one active version at a time |
| 200 concurrent checkouts (distinct quotes and keys, same customer and offer) | Row locks serialize them | 1 promoted order = 1 claim; 199 × 409 with stored revised quotes; no orders, claims or visits from them |
| Two checkouts sharing two limited rules | Fixed lock order | no deadlock |
| Lost checkout response; client retries | Key + fingerprint returns the saved outcome | one order, one claim |
| Postgres restarted mid-checkout | Rollback; retry with the same key | one claim |
| Overlapping or retried refunds | `refund_units` PK + key | each unit refunded at most once |
| Search guard hit | 503 `search_budget_exceeded` | counted; 0 on golden and load carts |
| Allocation mismatch | Quote rejected and logged | Σ = discount; ≤ unit price |

## 8. Alternatives considered

| Decision | Options | Choice and reason |
|---|---|---|
| Search | Greedy · brute force · DP · B&B · ILP/CP solver | **One exact B&B.** Greedy fails the trap carts. Brute force is exponential beyond about 10 units. DP state blows up with exclusivity and stacking. A solver adds a dependency and gives poor explanations. Greedy and brute force are kept as checks. |
| Bound | Sum of all application maxima · per-unit max · LP relaxation | **Per-unit max for non-stackables, sums elsewhere:** safe and tighter than summing every application. LP only if profiling shows weak pruning. |
| Budget overrun | Return the best found · fail explicitly | **Fail explicitly:** the brief requires the lowest valid total. |
| Publish | Replicas poll the DB · NOTIFY · gateway stamps | **Gateway stamps:** no window in which replicas price under different versions. |
| Redemption guard | `FOR UPDATE` · SERIALIZABLE · Redis · reserve at quote · conditional upsert | **Upsert after the visits lock:** handles a first claim, needs no retry loop and no second store; abandoned carts lock nothing. |
| Losing checkout | Commit the repriced order · roll back and return a revised quote | **Roll back + 409:** the customer must accept a new total. |
| Customer facts | DB read per quote · in-memory with data payloads · in-memory refreshed on signals | **Refresh on signal:** pricing doesn't block on the database, and an old payload can't overwrite newer state. |
| Split | Proportional floor · largest remainder on remaining balance | **Largest remainder on remaining balance:** sums exactly and never over-discounts a unit. |

## 9. Verification

| Check | Evidence |
|---|---|
| Golden totals | 40 carts we author in `harness/`, including the 8 greedy traps and every worked example from the brief. |
| Exact search | An exhaustive evaluator on small carts must agree with B&B on total and winner. Pruning on vs off: totals equal, node counts compared. The generator includes stacked order offers, post-item thresholds, ties, overlapping bundles, and savings above the subtotal. |
| Determinism | The same cart priced 1,000 times with frozen version, time and facts: totals and trace hashes identical across both replicas. Quote IDs and diagnostics are excluded. |
| Version under load | A publish mid-load. Every quote has one version, and requests admitted after activation carry the new stamp. 200 historical quotes replay to identical totals and traces, including some past redemption expiry. |
| Redemption race | 200 distinct quotes and keys, one customer and offer, both replicas: 1 promoted order, 199 repricing responses, nothing written by the losers. Replaying the winner's key returns the original order. |
| Exact money | `pgregory.net/rapid` properties: Σ = discount, unit and line capacity respected, refund conservation. Fixed cases: two 1¢ lines with two 1¢ discounts, and overlapping refund requests. |
| Metamorphic | With item-only rules, adding an unrelated item changes the total by exactly its gross price. Reordering is compared only where the tie and allocation rules allow it. |
| Latency | k6 constant arrival at **200 rps**, **500 rules**, **30-line carts**. Report achieved rate, dropped iterations, HTTP errors, budget failures and end-to-end p95 including persistence. If p95 ≥ 50 ms, capture a `pprof` profile and identify the fix. |

Indexing cuts candidate work, and the bound and the greedy start cut search work. Dense overlaps can still produce budget failures; the benchmark establishes how often on the tested workload.

## References

- Sandholm et al., *CABOB: A Fast Optimal Algorithm for Winner Determination in Combinatorial Auctions*, Management Science 2005. Exact branching and safe bounds.
- Schmidt & Fügenschuh, *A Column Generation Approach for Weighted Set Packing Problems with Forbidden Pairs*, OR Proceedings 2023 (Springer, 2025). Offer applications as subsets, conflicts as forbidden pairs; model only.
- Shopify Help Center, *Combining discounts*; Shopify API, *DiscountAllocation*. Item-before-order calculation and recorded line discounts. The exact split follows the Aptos example.
- Talon.One docs, *Customer session entity*. Offer availability is checked when the checkout closes.
- PostgreSQL docs, *NOTIFY* and *Date/Time Functions*. Delivery on commit; fixed-hour vs calendar-day intervals.
