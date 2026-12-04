# Appendix A — Pricing algorithm, rule semantics and verification

Appendix to the design document [`DESIGN.md`](../DESIGN.md), which is the submission. This appendix holds the detail behind it.

## 1. Rule model

Rules are JSON data published at runtime. A published version is immutable; a change creates a new version.

```json
{ "id": "X", "type": "bxgy", "buy": {"category": "shirts", "qty": 2}, "get": {"sku": "cap", "qty": 1},
  "priority": 10, "exclusivity_group": "apparel", "stackable": false,
  "window": {"from": "2026-08-01T00:00:00Z", "to": "2026-08-31T23:59:59Z"},
  "branches": ["*"], "channels": ["app", "till"], "limit": {"per_customer_days": 30} }
```

| `type` | Semantics |
|---|---|
| `percent_off` / `amount_off` | Per unit, on an `sku` or `category`; optional `min_qty`. An amount is capped at the unit price. |
| `bxgy` | Separate `buy` and `get` targets, using different units. The **cheapest** eligible `get` unit(s) are free. |
| `bundle` | A fixed price for a set of components. |
| `order_threshold` | Percent or amount off when the subtotal after item discounts is ≥ `min_subtotal`. |
| `nth_visit` | Percent or amount off the order when the customer has exactly N−1 visits so far this calendar month (UTC by default). A visit is a redeemed order. |
| `limit.per_customer_days` | Modifier on any type: once per customer per rolling 720 hours (fixed elapsed time, not calendar days), across all branches. |

**Calculation order.**

1. Non-stackable item rules apply to base prices; **each unit is used by at most one of them**.
2. Stackable item rules use no units and apply on the reduced unit prices, in tie order.
3. Order rules see the subtotal after steps 1–2. At most one non-stackable order rule applies; stackable order rules are added to it. Each saving is computed on that same subtotal, and the combined order saving is capped at the subtotal.

At most one rule per `exclusivity_group` is applied, at every level.

**Arithmetic.** A percent saving is `floor(base × pct / 100)`. Priority never beats a lower total; it only breaks ties.

**Publish-time validation.** A version is rejected as a whole, with every error listed, if any rule has:
- `pct` outside (0, 100]
- a negative or zero `amount`
- a `bundle` price ≥ the sum of its components' prices
- `buy.qty` or `get.qty` < 1
- an unknown `type` or field
- a duplicate `id`
- a window whose `from` ≥ `to`

## 2. Compile

Each version compiles into an immutable `CompiledRuleSet` at publish, and at replica boot for every stored version:

- `sku → []rule` and `category → []rule` indexes, plus a list of cart-wide rules
- exclusivity-group bitsets
- rules pre-sorted in tie order

## 3. Search: one exact branch-and-bound

1. **Candidates.** Look up rules from the index, then filter by window (at `evaluated_at`), branch, channel, `min_qty` and facts. Each rule filtered out gets a reason.
2. **Unit classes.** Units collapse into classes `(sku, unit_price)`. The search branches on how many units of a class an application takes, which removes symmetric duplicates. `bxgy` applications are built over price-sorted classes, so the free unit is always the cheapest eligible one.
3. **Branching** (depth-first, in tie order).
   - Each candidate rule is either excluded or included. Including a non-stackable item rule also chooses its application count per unit class, and the **total count must be ≥ 1**. Count 0 is the same as excluding the rule and would be explored twice.
   - Order rules are branched last, so leaving out a stackable rule that drops the subtotal below a threshold is possible when it is cheaper.
   - The whole cart is one search: cart-wide rounding and thresholds can couple item groups that look independent, so there is no decomposition.
4. **Bound** (never underestimates remaining savings, so pruning cannot drop the optimum). It adds:
   - the savings fixed so far
   - plus, for each still-free unit, the largest non-stackable item saving any open rule could credit to that unit. Each unit is counted once:
     - `percent_off` / `amount_off`: the unit's own saving.
     - `bxgy`: the whole saving is credited to the free unit; the buy units get 0.
     - `bundle`: each component unit is credited `bundle_saving × unit_price / bundle_sum`, rounded up. Crediting the full saving to every component would also be safe, but it would make pruning weak.
   - plus the **sum** of open stackable item savings, computed at base prices
   - plus the largest open non-stackable order saving **plus the sum of all open stackable order savings**, each computed on the largest reachable subtotal and with thresholds assumed met

   The total is capped at the subtotal. Order savings are summed, not maxed: two stackable order offers worth $3 and $4 save $7 together, so bounding them by $4 could prune the winner.

   **Pruning rule:** a branch is cut only when `bound < best savings`, i.e. strictly worse. A branch whose bound *equals* the best savings stays open. When a complete answer has the **same** total as the current best, the two are compared by the full tie order below, and the winner becomes the new best. This matters because the search starts from the greedy answer. Pruning on `≤`, or keeping the first answer found, would return greedy's choice instead of the one the tie order picks, and the tie-break golden carts would fail.
5. **First answer to beat:** the greedy result. It is also logged as the baseline.
6. **Tie order** (a total order over complete answers):
   1. Lowest total.
   2. Applied rules, each list sorted by (priority desc, id asc), compared element by element. The first difference decides: higher priority wins, then lower id. **If one list is a prefix of the other, the shorter list wins** (fewer promotions for the same price).
   3. Canonical unit assignment: the (rule, line, unit) triples sorted, compared element by element; lexicographically smaller wins.

   Go map iteration is never used for ordering.
7. **Search budget:** 200k nodes **and** 35 ms of wall time, whichever comes first. If either runs out before the optimum is proven, the quote fails with `search_budget_exceeded` (HTTP 503) and is counted. It never returns a price it hasn't proved optimal. A successful answer is still fully deterministic. A time-limit failure is an error, never a different price, and the harness asserts that budget failures are 0 on golden and load carts.

   **Guard vs target:** the 35 ms limit is a *guard* that stops one search from running away. The 50 ms end-to-end p95 is a *target* that k6 measures.

   **Replay is exempt from the 35 ms guard.** It runs the same deterministic 200k node budget, which the original search passed, so the same answer is reached. Its only time limit is a separate 2 s deadline. A quote accepted once can therefore always be reproduced, even under load.

   **Expected panel question:** "Why does a till get a 503 instead of a valid greedy price flagged non-optimal?" **Answer:** the brief requires the lowest valid total, and the complaint it describes is exactly a till charging more than the app. A flagged greedy price would reproduce that bug silently. The measured count on load carts is 0, and the budget sits well above the measured p99 node count and time.

**Latency argument.**
- The index reduces 500 rules to the few that touch the cart.
- Branching width is at most 30 unit classes.
- The greedy first answer makes the bound effective from the first node.
- The node and time budget caps the worst case. Time per node is measured in a Go benchmark, so 200k nodes can be checked against 35 ms.

**Persistence boundary.** The *pricing calculation* reads only in-memory inputs: the preloaded compiled version and the in-memory facts. The *quote response* then waits for one PostgreSQL insert of the quote and its allocations, and is sent only after commit. The reported p95 is end-to-end and includes that insert.

**Verification of exactness:** brute force on random small carts, and the same carts with pruning on vs off.

## 4. Trace

```json
{ "version": 12, "subtotal": 5000, "discount": 1600, "total": 3400,
  "applied":  [{"rule": "Y", "units": ["shirt#1", "shirt#2"], "saving": 1600}],
  "rejected": [{"rule": "X", "reason": "worse_total"}],
  "lines":    [{"line": 1, "sku": "shirt", "qty": 2, "allocations": [{"rule": "Y", "amount": 1600}]}] }
```

- **Reasons:** `worse_total`, `exclusive_with:<rule>`, `limit_used`, `threshold_not_met`, `min_qty_not_met`, `outside_window`, `not_eligible`, `not_stackable`, `nth_visit_mismatch`.
- **Units** are named `sku#n`, numbered per SKU in line order.
- **`trace_hash` covers only the trace above**, which is a pure function of (cart, version, facts, `evaluated_at`). The quote ID, timings, node counts and replica ID live outside it, in the response envelope and `debug`.

## 5. Allocation and refunds

Each saving is stored **per unit**: `(line, unit, rule, amount)`. A unit's **capacity** is its price minus everything already allocated to it.

- **Item rules.** The saving goes to the units the rule used. A bundle or bxgy saving that spans several units is split by largest remainder, weighted by each unit's capacity.
- **Order rules** are applied **one at a time in tie order**. Each rule's *actual* saving is `min(computed saving, remaining capacity of the order)`. Example: two compatible $80 discounts on a $100 cart give $80 + $20 = $100, never $160. The search scores combinations with these same capped amounts. Each saving is then allocated against the remaining capacity left by earlier rules:
  1. First split across lines: weight = the line's remaining capacity; largest remainder; ties to the last line.
  2. Then split within each line across its units the same way.

  Because the saving is capped at the total capacity, each exact share is at most that unit's capacity. A unit receives the extra cent only when its remainder is positive, so floor < exact share ≤ capacity, and therefore floor + 1 ≤ capacity. So **no unit is ever allocated more than it costs**. Example: two 1¢ discounts over two 1¢ lines give one cent to each line, not two to the last.
- **Brief's example:** 1000 over three equal $10 lines gives 333 / 333 / 334.
- **Refund** of any set of units = Σ (unit price − stored allocations). Returning the line carrying 334 refunds 666. Partial quantities work because the split is stored per unit at quote time.
- **Each unit is refunded at most once.** `refund_units` has PK `(order_id, line_no, unit_no)`, and every refund request carries an idempotency key. A retry returns the original refund. A request that includes an already-refunded unit is rejected without writing anything.

## 6. Alternatives considered

| Decision | Options | Choice and reason |
|---|---|---|
| Search | Greedy · brute force · DP · B&B · ILP/CP solver | **One exact B&B.** Greedy fails the trap carts. Brute force is exponential beyond about 10 units. DP state blows up with exclusivity and stacking. A solver adds a dependency and gives poor explanations. Greedy and brute force are kept as checks. |
| Search shortcuts | Decomposition · memoization · dominance · LP bounds | **Deferred.** Each can break exactness through rounding or threshold coupling. Added only if profiling needs it, and behind the brute-force check. |
| Budget overrun | Return the best found · fail explicitly | **Fail explicitly:** the brief requires the lowest valid total. |
| Publish | Replicas poll the DB · NOTIFY · gateway stamps | **Gateway stamps:** the only option with no window in which replicas price under different versions. |
| Redemption guard | `FOR UPDATE` · SERIALIZABLE · Redis · reserve at quote · conditional upsert | **Upsert:** handles the first claim, needs no retry loop and no second store, and abandoned carts lock nothing. |
| Losing checkout | Commit the repriced order · roll back and return a revised quote | **Roll back + 409:** the customer must accept a new total before anything commits. |
| Customer facts | DB read per quote · in-memory updated from NOTIFY payloads · in-memory refreshed on NOTIFY signals | **In memory, refreshed on signal:** pricing doesn't block on the database. A notification only names the customer; one listener re-reads that customer's facts in order, so an older payload can never overwrite a newer snapshot. |
| Split | Proportional floor · largest remainder on remaining capacity | **Largest remainder on remaining capacity:** sums exactly and never over-discounts a unit. |

## 7. Verification

- **Golden pack:** 40 golden carts, including the 8 greedy traps.
- **Determinism:** 1,000 runs of the same cart with a **fixed version, fixed `evaluated_at` and fixed facts** must give an identical total and `trace_hash`. Generated quote IDs are excluded from the hash.
- **Differential:** random small carts priced by B&B and by brute force must agree on total and trace. The generator deliberately includes **stacked order discounts**, thresholds near the subtotal, equal-total ties, and order savings that exceed the subtotal. Pruning on vs off is also compared.
- **Metamorphic:**
  - Shuffling line order doesn't change the total.
  - In a rule set **with no order-level rules**, adding an item that no rule targets raises the total by exactly its price. (With order rules, a new item can legitimately trigger a threshold.)
- **Replay under load:** a publish mid-load, then 200 replays of old quotes while load continues. All 200 must match; none may fail on time.
- **Redemption race:** 200 **distinct quotes with distinct idempotency keys**, all for the same customer and the same limited offer, redeemed concurrently across both replicas. Distinct quotes are needed so that `UNIQUE(quote_id)` and the idempotency key cannot produce the single winner by themselves; only the 720-hour guard can. Expected: exactly **one committed order whose applied rules include the offer**, and its ID matches the one claim row. 199 responses are 409, each carrying a **stored** revised quote (stored on purpose, so it can be redeemed or replayed). No order, claim or visit is written for the 199. The checker queries `orders` joined with `quotes.trace`, not just `redemptions`.
- **Chaos:** the scripts in DESIGN §5.
- **Refunds:** concurrent and retried refunds of the same unit return its amount exactly once.
- **Property tests (Level 3, `pgregory.net/rapid`):**
  - Σ allocations = discount.
  - 0 ≤ allocation ≤ unit capacity, including stacked order rules.
  - Line order doesn't change the split, apart from the last-line tie rule.
  - Refunded + kept = original.
- **Load report:** requested vs achieved request rate, failure count (including `search_budget_exceeded`), dropped iterations, and end-to-end p95 including the quote insert. If p95 ≥ 50 ms, capture a `pprof` profile and report the fix.

## References

- Sandholm et al., *CABOB*, Management Science 2005. Branching on bids and bound-based pruning.
- Schmidt & Fügenschuh, *Weighted Set Packing with Forbidden Pairs*, OR Proceedings 2023. Model only.
- Shopify Help Center, *Combining discounts* and *Amount off discounts*. Calculation order and threshold basis.
- Shopify Storefront API, *DiscountAllocation*. Line-allocation data model.
- Talon.One, *Customer session entity*. Claim at close; open carts don't reserve offers.
- PostgreSQL docs, *NOTIFY*. Notifications are delivered only when the transaction commits.
