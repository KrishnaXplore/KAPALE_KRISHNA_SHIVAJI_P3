# Pricing algorithm, rule semantics and verification

Companion to [`DESIGN.md`](../DESIGN.md).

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
| `limit.per_customer_days` | Modifier on any type: once per customer per rolling 30 × 24 h, across all branches. |

**Calculation order.**

1. Non-stackable item rules apply to base prices; **each unit is used by at most one of them**.
2. Stackable item rules use no units and apply on the reduced prices, in tie order.
3. Order rules apply to the subtotal after steps 1–2. At most one non-stackable order rule applies; stackable order rules are added to it. Each is computed on the same subtotal, with no compounding.

At most one rule per `exclusivity_group` is applied, at every level.

**Arithmetic.** A percent saving is `floor(base × pct / 100)`. A saving never exceeds its base, and the total never goes below 0. Priority never beats a lower total; it only breaks ties.

## 2. Compile

Each version compiles into an immutable `CompiledRuleSet` at publish:

- `sku → []rule` and `category → []rule` indexes, plus a list of cart-wide rules
- exclusivity-group bitsets
- rules pre-sorted in tie order

## 3. Search

1. **Candidates.** Look up rules from the index, then filter by window (at `evaluated_at`), branch, channel, `min_qty` and the customer facts. Each rule filtered out gets a reason.
2. **Unit classes.** Units collapse into classes `(sku, unit_price)`. The search branches on how many units of a class an application takes, which removes symmetric duplicates. `bxgy` applications are built over price-sorted classes, so the free unit is always the cheapest eligible one.
3. **Decomposition** (CABOB). Item rules that share no unit class and no group are solved independently. A threshold order rule couples the components it covers, so those are searched jointly.
4. **Branch-and-bound** (depth-first, in tie order).
   - Each rule is either excluded or included. Including a non-stackable item rule also chooses its application count per unit class.
   - Order rules are branched last, so a stackable rule that pushes the subtotal below a threshold can be left out when that is cheaper.
   - The first answer to beat is the greedy one.
   - **Bound:** savings so far + the best per-unit saving of each unit still free + stackable savings at base prices + the largest order saving still reachable. It never underestimates, so pruning is exact.
5. **Tie order:**
   1. Lowest total.
   2. Applied rules sorted by (priority desc, id asc), compared element by element.
   3. Canonical unit assignment.

   Go map iteration is never used for ordering.

**Latency argument.**
- The index reduces 500 rules to the few that touch the cart.
- Branching width is at most 30 unit classes.
- Components are small.
- The greedy first answer makes the bound effective from the first node.
- There is no I/O.
- A node budget of 200k is the safety valve.

## 4. Trace

```json
{ "quote_id": "Q-1", "version": 12, "subtotal": 5000, "discount": 1600, "total": 3400,
  "applied":  [{"rule": "Y", "units": ["shirt#1", "shirt#2"], "saving": 1600}],
  "rejected": [{"rule": "X", "reason": "worse_total"}],
  "lines":    [{"line": 1, "sku": "shirt", "qty": 2, "allocations": [{"rule": "Y", "amount": 1600}]}] }
```

- **Reasons:** `worse_total`, `exclusive_with:<rule>`, `limit_used`, `threshold_not_met`, `min_qty_not_met`, `outside_window`, `not_eligible`, `not_stackable`, `nth_visit_mismatch`.
- **Units** are named `sku#n`, numbered per SKU in line order.
- Timings, node counts and the replica ID go in a separate `debug` object. It is **not** part of the trace or of `trace_hash`, so 1,000 runs and replays compare equal.

## 5. Allocation and refunds

- An item-rule saving goes to the units it used. A bundle saving is split over its units by largest remainder, weighted by price.
- An order saving is split across lines by **largest remainder**, weighted by each line's net, **ties to the last line**. Example: 1000 over three equal lines gives 333 / 333 / 334.
- A refund reads the stored allocation: returning the line carrying 334 refunds 666. A partial quantity is split within the line the same way.

## 6. Alternatives considered

| Decision | Options | Choice and reason |
|---|---|---|
| Search | Greedy · brute force · DP · B&B · ILP/CP solver | **B&B.** Greedy fails the trap carts. Brute force is exponential beyond about 10 units. DP state blows up with exclusivity and stacking. A solver adds a dependency and gives poor explanations. |
| Bound | Per-unit max · LP relaxation | **Per-unit max:** cheap. LP only if profiling shows weak pruning. |
| Publish | Replicas poll the DB · NOTIFY · gateway stamps | **Gateway stamps:** the only option with no window in which replicas price under different versions. |
| Redemption guard | `FOR UPDATE` · SERIALIZABLE · Redis · reserve at quote · conditional upsert | **Upsert:** handles the first claim, needs no retry loop and no second store, and abandoned carts lock nothing. |
| Customer facts | DB read per quote · in-memory + NOTIFY | **In memory:** pricing must not block on the database. |
| Split | Proportional floor · largest remainder | **Largest remainder**, as in the brief. |

## 7. Verification

- **Golden pack:** 40 golden carts, including the 8 greedy traps.
- **Determinism:** the same cart priced 1,000 times gives identical results.
- **Differential:** random small carts priced by B&B and by brute force must agree. Pruning on vs off is also compared.
- **Metamorphic:** shuffling lines and adding an item no rule touches must not change the result.
- **Replay under load:** a publish mid-load, then 200 replays of old quotes.
- **Redemption race:** 200 concurrent redeems across both replicas give exactly 1 claim.
- **Chaos:** the scripts in DESIGN §5.
- **Property tests (Level 3, `pgregory.net/rapid`):**
  - Σ allocations = discount.
  - 0 ≤ each allocation ≤ its line amount.
  - Line order doesn't change the split, apart from the last-line tie rule.
  - Refunded + kept = original.
- **Latency:** k6 at 200 rps constant arrival, with 500 rules and 30-line carts. If the target is missed, capture a `pprof` profile and report the fix.

## References

- Sandholm et al., *CABOB*, Management Science 2005. Branching on bids, bounds, decomposition.
- Schmidt & Fügenschuh, *Weighted Set Packing with Forbidden Pairs*, OR Proceedings 2023. Model only.
- Shopify Help Center, *Combining discounts* and *Amount off discounts*. Calculation order and threshold basis.
- Shopify Storefront API, *DiscountAllocation*. Line-allocation data model.
- Talon.One, *Customer session entity*. Claim at close; open carts don't reserve offers.
