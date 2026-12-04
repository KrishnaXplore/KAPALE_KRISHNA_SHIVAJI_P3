# Pricing algorithm, rule semantics and verification

Companion to [DESIGN.md](../DESIGN.md). Given a priced cart (prices from the pinned catalog version), an immutable rule version, an evaluation time and a customer-facts snapshot, return the **lowest valid total**, a canonical trace and the exact discount on every unit. Schema: [`schema/rule.v1.schema.json`](schema/rule.v1.schema.json); examples: [`schema/examples/`](schema/examples/).

## 1. Rule model (schema v1)

A promotion is **configuration**, not code. It is built from five typed parts; the optimizer knows only these parts, never "rule types".

```text
Promotion = Eligibility  (stage 1: who, when, where)
          + Pattern      (stage 2: which unit groups an application needs)
          + Benefit      (what one application, or the order, gets)
          + Requires     (stage 3: conditions on the final item subtotal)
          + Policy       (stacking, exclusivity, standalone, priority, repeat, customer limit)
```

```json
{
  "schema_version": 1, "id": "BURGER3_DESSERT50", "limit_key": "BURGER3_DESSERT50",
  "name": "3 burgers + spend 1,000: 50% off cheapest dessert on 5th visit", "enabled": true,
  "availability": {"from": "2027-04-01T00:00:00Z", "to": "2027-05-01T00:00:00Z",
                   "branches": ["*"], "channels": ["app", "till"]},
  "eligibility": {"all": [{"customer.visits_this_month": {"eq": 4}},
                          {"not": {"branch": {"in": ["B12"]}}}]},
  "pattern": [
    {"slot": "buy",  "select": {"category": {"in": ["burgers"]}}, "qty": 3, "role": "qualifier"},
    {"slot": "gift", "select": {"category": {"in": ["desserts"]}}, "qty": 1, "role": "target", "pick": "cheapest"}
  ],
  "benefit": {"type": "percent_off", "slot": "gift", "basis_points": 5000},
  "requires": {"items_subtotal": {"gte": 100000}},
  "policy": {"priority": 10, "stackable": false, "exclusivity_group": "food",
             "standalone": false, "repeat": {"max": 1}, "customer_limit": {"count": 1, "window_hours": 720}}
}
```

### Building blocks

| Part | Primitives |
|---|---|
| Selector tree (`all` / `any` / `not`) | `sku`, `category`, `brand`, `tags` (`any`/`all`), `unit_price` (`gte`/`lte`), `attribute` (`eq`/`in`) |
| Eligibility tree (`all` / `any` / `not`) | `branch`, `channel`, `day_of_week`, `time_of_day` (business timezone), `customer.visits_this_month`, `customer.segment`, `cart.gross_subtotal`, `cart.qty` (selector, count; no consumption) |
| Pattern slot | `select`, `qty` ≥ 1, `role` = `qualifier` (consumed, not discounted) or `target` (consumed and discounted), `pick` = `any` / `cheapest` / `most_expensive` |
| Item benefit (needs a pattern) | `percent_off` (bp, per target unit), `amount_off` (per target unit), `unit_price` (set each target unit to a price), `bundle_price` (whole application, all slots, costs this amount) |
| Order benefit (empty pattern) | `order_percent_off` (bp), `order_amount_off` |
| Requires | `items_subtotal` (`gte`/`lt`) — subtotal after all item discounts of the candidate |
| Policy | `priority`, `stackable`, `exclusivity_group`, `standalone` (no other rule may apply with it), `repeat.max` (applications per cart; default unlimited for item rules), `customer_limit` (`count` per `window_hours`, keyed by `limit_key`) |

The six Aptos rule types are **templates** that compile to this model (see `schema/examples/`):

| Aptos type | Compiled form |
|---|---|
| % or fixed off item/category | one `target` slot (qty 1) + `percent_off` / `amount_off`, unlimited repeat |
| Buy X get Y, cheapest free | `qualifier` slot (X) + `target` slot (Y, `pick: cheapest`) + `percent_off` 10000 |
| Bundle price | N slots + `bundle_price` |
| Order spend threshold | empty pattern + `requires.items_subtotal` + order benefit |
| Nth visit in month | `eligibility: customer.visits_this_month eq N−1` + order (or item) benefit |
| Once per 30 days | `policy.customer_limit {count: 1, window_hours: 720}` |

**Tiered** offers (3 for 10 %, 5 for 20 %) are several rules in one exclusivity group; the optimizer picks the best tier. **Spend X get Y** is a target slot plus `requires.items_subtotal`. No new primitive is needed for either.

### Condition stages (what keeps composable rules exact)

Every condition is classified at publish. A rule whose conditions cannot all be staged is **rejected**.

| Stage | Known | Conditions | Use in search |
|---|---|---|---|
| 1 Context | before search | availability, eligibility tree, customer limit, `enabled`, revocation | filter the rule out with a reason |
| 2 Pattern | while assigning units | slots, selectors, qty, pick, repeat | generate applications lazily |
| 3 Final | at a complete candidate | `requires.items_subtotal` | checked on the candidate's final item subtotal |

Rejected at publish: conditions on another promotion's outcome, on totals after order discounts, self-reference, depth > 6, > 32 condition nodes, > 16 selector leaves, > 4 slots, slot qty > 20, `repeat.max` > 50. These limits are what make the latency budget arguable (§4).

### Domain definitions

- **Unit**: one item of a line; units of a line are identical (same SKU, attributes, catalog price). Unit key = (line, index).
- **Visit**: one committed, non-cancelled order of the customer, at any branch or channel, in the business-calendar month of the configured timezone (default UTC). Multiple orders on one day are multiple visits. ([ADR 0007](decisions/0007-visit-is-committed-order.md))
- **Customer limit**: at most `count` committed redemptions per `limit_key` in the trailing `window_hours` elapsed hours. Eligible again at exactly `window_hours`. `limit_key` defaults to `id`, cannot change for an existing ID, and IDs are never reused ([security.md](security.md#promotion-id-lifecycle)).
- **Validity window**: half-open `[from, to)`.

## 2. Compatibility policy (the single source of truth)

All unit and rule interactions are decided by this table, implemented in one module (`compat`), never inside individual rule handlers.

| Pair | Same unit? | Same cart? |
|---|---|---|
| Non-stackable item app ↔ non-stackable item app (any rules, incl. same rule) | **No** — a unit is consumed by at most one non-stackable application, whether as qualifier or target | yes, if units disjoint |
| Stackable item app ↔ non-stackable item app | **Yes** — stackable applies to the unit's remaining price after non-stackable discounts | yes |
| Stackable item app ↔ stackable item app (different rules) | **Yes**, applied in tie order on the remaining price | yes |
| Same stackable rule, repeated | **No** — its applications use distinct units | — |
| Order rule ↔ anything | consumes no units | non-stackable order rule: no other order rule; stackable order rules combine |
| Two rules in the same `exclusivity_group` | — | **No** — at most one distinct rule per group, across item and order rules |
| `standalone: true` rule ↔ any other rule | — | **No** |
| Any rule with zero effective saving | — | dropped from the applied list (cannot win ties by appearing) |

**Evaluation order** of a complete candidate: non-stackable item discounts on gross unit prices → stackable item discounts in tie order on remaining unit prices → stage-3 checks on the item subtotal *S* → order discounts in tie order, each `min(nominal(S), payable)`. Percent savings round down.

## 3. `pick` semantics (cheapest / most expensive)

For rule *r* and a slot *s* with `pick: cheapest`, let *T* be all units *r* places in *s* across all its applications. The **pool** is every unit matching *s*'s selector that is **not consumed by another rule's application** — it includes units left unused and units *r* itself uses as qualifiers or in other slots. Order units by key (unit price ↑, line ↑, unit ↑). The candidate is valid only if *T* are exactly the first |*T*| units of the pool by that key. `most_expensive` mirrors this; `any` has no constraint.

Consequences, each with a golden cart:

| Case | Result |
|---|---|
| Buy 2 get cheapest free, items 100 / 200 / 300, same selector | 100 is free (200, 300 qualify). The search cannot make 300 "cheapest" by spending 100 as a qualifier. |
| Equal prices on different lines | earlier line's unit is the reward |
| Repeated applications (buy 2 get 1 ×2 over 6 items) | the two cheapest units overall are free |
| Competing rule takes the cheapest unit (40 % off it) | the next cheapest remaining unit is free; allowed, because the competitor consumed it |
| Qualifier and target selectors partly overlap | pool rule above applies unit by unit |

Because units of a line are identical, the check runs per line class: violated iff some pool line has key strictly below the highest-key line holding a target unit.

## 4. Optimization

### Formulation

Units *U* with prices *p_u*. After stage 1, rules *R*. An **application** *a* of rule *r* assigns units to every slot of *r*. Choose a set *A* of applications and a set *O* of order rules such that:

1. each unit is in at most one non-stackable application;
2. each stackable rule's applications are unit-disjoint;
3. applications per rule ≤ `repeat.max`; `pick` validity (§3) holds;
4. ≤ 1 distinct chosen rule per exclusivity group; a `standalone` rule is chosen alone;
5. order rules: one non-stackable, or any set of stackable;
6. every chosen rule's stage-3 condition holds at the final item subtotal *S*;

minimising **total = S − order savings(S)** under the evaluation order of §2. This is weighted set packing with conflicts (NP-hard), hence exact branch-and-bound with explicit limits rather than greedy.

### Search

1. **Index and filter** (stage 1). Inverted index attribute value → rule bitset; OR the bitsets of the cart's lines, AND with the cart-wide list; evaluate compiled eligibility plans. Each rule dropped here gets a stage-1 reason.
2. **Unit classes.** Identical units on a line form one class; applications choose *counts per class*, never individual units (symmetry reduction). Canonical unit indices are assigned after the search.
3. **Incumbent.** Greedy by tie order (taking `pick` constraints into account) gives a feasible start; if its result is invalid the undiscounted cart is the incumbent.
4. **Branching.** Rules are visited in **tie order** (priority ↓, id ↑). For each: include with an application vector, or skip. Applications are generated lazily, most valuable first, as count vectors per slot over available classes, honouring `repeat.max`. Exclusivity and standalone are checked as rules are included. `pick` checks are deferred to complete item assignments (they depend on later consumption).
5. **Leaf.** Validate `pick`; apply stackable rules (include/skip each, in tie order); evaluate order options; check stage 3; compare.

### Bound (safe)

Upper bound on further saving = fixed saving so far + Σ over unresolved rules of min(`repeat.max` × max saving per application, saving capacity of the still-available matching target units at gross price) + Σ stackable capacity at gross + Σ order nominal at gross subtotal; saturated at the gross cart. Conflicts are ignored (overestimate is safe). Prune only if `gross − bound` is **strictly greater** than the incumbent's total (ties are never pruned).

### Speed-ups and when each is valid

| Technique | Valid when | Effect |
|---|---|---|
| Unit classes | always | collapses identical units |
| Lazy generation, best-first | always | finds good incumbents early |
| Conflict graph + **component decomposition** | item stage only; rules share no unit class, group or standalone; and no eligible rule has a stage-3 condition or order threshold (order percent/amount without threshold is monotone in *S*, so each component may minimise its own subtotal) | independent sub-searches add instead of multiply |
| **Memoization** of item-stage sub-problems keyed by (rule index, available-class vector, occupied groups) | same precondition as decomposition | removes repeated sub-trees |
| **Dominance** within one rule: drop an application vector whose unit use is component-wise ≥ another's with ≤ saving | slots with `pick: any`, rule has no stage-3 condition | fewer branches |
| Bitsets for groups and candidate sets | always | cheap conflict checks |

When the precondition fails (threshold or `items_subtotal` couples components), the search runs jointly; the bound still applies.

### Deterministic winner

Compare (1) total; (2) the **characteristic vector of chosen rules in tie order**: at the first rule where the candidates differ, the one that **includes** it wins (higher priority wins; it decomposes over independent components, unlike a sorted-list prefix rule); (3) canonical unit assignment in (line, unit) order. Rules with zero saving are not "chosen". The trace is built from the winner in a fixed traversal order. No map iteration, clock or randomness.

### Limits (explicit, never a silently worse price)

| Limit | Value | On breach |
|---|---|---|
| Calculation deadline | 35 ms (quote), 2 s (replay) | `503 search_budget_exceeded` |
| Work budget | 200,000 units (nodes + generated vectors), saved with the quote | same |
| Cart | ≤ 100 lines, ≤ 99 per line, ≤ 500 units | `400 cart_too_large` |
| Rule set | ≤ 2,000 rules, ≤ 1 MiB JSON, per-rule limits in §1 | publish rejected |

### Worst-case size and why the budget holds

Unpruned, *k* overlapping include/skip decisions cost 2^*k* leaves (20 → 1 M, 30 → 1 G), so the design never relies on the raw tree:

- **Indexing** reduces 500 rules to those whose selectors match the cart's lines; a 30-line restaurant cart typically touches a few categories, not all 500 rules.
- **Decomposition** turns one search over *k* = Σ*k_i* rules into independent searches of size *k_i*: cost Σ2^*k_i* instead of 2^*k*. Ten components of 3 rules cost 80 leaves, not 1 G.
- **Unit classes** make the branching factor depend on lines and slot quantities, not units: 30 lines × qty 5 is 30 classes, not 150 units.
- **Exclusivity groups** cap how many rules of a group can be chosen together; tiers in one group cost |group| + 1 branches, not 2^|group|.
- **Publish limits** (§1) bound slots, quantities and repeats per rule; **simulation** rejects a rule set whose benchmark corpus exceeds the budget.
- What remains — many overlapping rules coupled by an order threshold over many lines — is exactly the adversarial corpus below. It is measured and its budget-error rate reported, not assumed away.

**Benchmark corpora** (fixed seeds, committed under `harness/load/corpora`): *representative* (menu-like catalog, 500 rules, ≤ 30 lines, 3–8 matching rules per cart); *dense overlap* (every line matched by 10–20 rules, shared groups, stacking); *adversarial* (thresholds coupling all components, overlapping `pick` slots, max quantities). Each reports p50/p95/p99, work units and budget-error rate.

ns per work unit is calibrated by benchmark so 200k units fit in 35 ms; budget errors are a metric with an alert. A rule set whose benchmark corpus exceeds the budget on representative carts fails **simulation** before publish ([api.md](api.md#control-plane)).

## 5. Money, allocation and trace

- Integer minor units (`int64`), basis points, 128-bit intermediates for every product; percentages round down.
- **Item savings** go to their target units (`bundle_price` savings spread over all the application's units by largest remainder weighted by unit price).
- **Order savings** are spread over the **remaining balances of lines**, then over units of each line, by largest remainder; ties go to the **last** line / unit. Allocations are subtracted before the next rule.
- Every unit stores `paid = price − Σ its discounts`. Refunds return the stored `paid` of specific units; current rules and rounding play no part.

**Invariants (checked on every quote in tests, and by the invariant checker over stored data):**

| # | Invariant |
|---|---|
| M1 | gross − total discount = total |
| M2 | Σ line discounts = total discount; Σ allocations of a rule = its actual saving |
| M3 | Σ unit `paid` = total |
| M4 | 0 ≤ unit discount ≤ unit price; no negative `paid` |
| M5 | Σ refunded ≤ Σ paid per order; each unit refunded at most once |
| M6 | no floating-point type in pricing or money code |

Worked: $10 across three $10 lines → **333, 333, 334**; returning the 334 line refunds **666**. Aptos greedy trap → **$34** (Y on both shirts); greedy gives $40.

**Trace** (canonical, hashed): rule-set version, catalog version, totals, applied rules with units and savings, rejected rules with one reason each by precedence: `revoked` > `disabled` > `outside_window` > `branch_or_channel` > `facts_unavailable` > `limit_used` > `eligibility_false` > `no_matching_units` > `standalone_conflict` > `exclusive_with:<id>` > `unit_conflict:<id>` > `threshold_not_met` > `worse_total` > `tie_break`. Quote ID, timings and replica ID are outside the hash.

## 6. Verification

| Check | Evidence |
|---|---|
| Oracle | Independent brute force (no shared search code) on ≥ 10,000 seeded carts covering every primitive, pick mode, stacking pair, group, standalone and stage-3 case: same total and chosen rules as B&B; pruning on/off identical |
| Golden carts | 40 local carts incl. 8 greedy traps and every case in §3; official pack, if supplied, reported separately |
| Determinism | 1,000 runs and both replicas: identical totals and trace hashes |
| Money | `rapid` properties for M1–M5, incl. two 1¢ lines with two 1¢ discounts and overlapping refunds |
| Fuzz | parser and compiler never panic; never accept an invalid rule |
| Performance | benchmarks per stage (§ latency budget in DESIGN.md); representative and adversarial corpora; each speed-up measured on/off |

## References

- Sandholm et al., *CABOB*, Management Science 2005 — branch-and-bound for set packing. [Paper](https://pubsonline.informs.org/doi/10.1287/mnsc.1040.0336)
- Composable conditions/effects in commercial engines: [Talon.One rules](https://docs.talon.one/docs/product/rules/overview), [commercetools cart discounts](https://docs.commercetools.com/api/projects/cartDiscounts), [Shopify discount combinations](https://help.shopify.com/en/manual/discounts/discount-combinations).
- PostgreSQL `LISTEN` before snapshot; `clock_timestamp()` vs `now()`: [PostgreSQL docs](https://www.postgresql.org/docs/16/functions-datetime.html).
- Largest remainder with ties to the last line, and the $34 example: Aptos P3 brief.
