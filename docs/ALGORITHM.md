# P3 Pricing Algorithm, Rule Semantics, and Verification

Companion to [DESIGN.md](../DESIGN.md). Given a priced cart, immutable rule version, evaluation time, and customer facts, return the lowest valid total, stable trace, and the exact discounts attributed to each unit.

## 1. Rules and money

```json
{
  "id": "two-shirts-free-cap",
  "type": "bxgy",
  "buy": {"category": "shirts", "qty": 2},
  "get": {"sku": "cap", "qty": 1},
  "priority": 10,
  "exclusivity_group": "apparel",
  "stackable": false,
  "branches": ["*"],
  "channels": ["app", "till"],
  "limit": {"per_customer_days": 30}
}
```

| Rule | Semantics |
|---|---|
| `percent_off`, `amount_off` | Discount an eligible SKU or category per selected unit, capped by what that unit still costs. |
| `bxgy` | Qualifying and reward units are distinct. Rank the eligible available rewards by their original unit prices. The cheapest are free. Break equal-price ties by line and unit order. |
| `bundle` | Match the component quantities and charge the bundle price when it saves money. |
| `order_threshold` | Discount the order if the subtotal after item discounts reaches the minimum. |
| `nth_visit` | Qualify when the completed-order count in the configured business-calendar month is N−1. Default timezone is UTC. Checkout revalidates the count. |
| `limit.per_customer_days` | Restrict a promotion to one successful redemption per customer per 720 elapsed hours, using its stable rule ID across branches and versions. |

Validate supported rule types, fields, dates, amounts, and selectors at publish. Half-open validity windows include the start and exclude the end. All money uses integer minor units. Percentages use integer basis points. Round computed percentage savings down and handle multiplication with checked or wider intermediates.

One non-stackable item application can claim a given unit. This includes qualifying as well as discounted units. Repeat applications of the same rule use distinct units for that rule. Stackable item applications may share units under the offer's constraints. Each exclusivity group permits one distinct chosen rule, including conflicts between item and order rules. Order rules consume no units. Apply non-stackable item discounts first, then stackable item discounts in priority descending and rule ID ascending order. Calculate order thresholds and nominal percentages from the subtotal after all item discounts. Apply the selected order discounts in that same stable order, capping each actual saving at the amount still payable.

## 2. Exact search

1. **Compile and filter.** Index immutable rules by SKU and category, including buy, gift, and bundle selectors. Keep a separate cart-wide rule list. Filter only on conditions independent of later choices, such as branch, time window, and pinned customer facts. Test order thresholds using the actual item subtotal of the branch being evaluated.
2. **Build a valid incumbent.** Use greedy to seed the search. If its result violates any constraint, start with the undiscounted cart. The incumbent is a feasible price.
3. **Explore item choices lazily.** Branch over include/skip, repeat counts, and canonical unit assignments. Track units already claimed and occupied exclusivity groups. Try promising choices first with stable tie order. For buy-X-get-Y, check the cheapest reward against units available to that application after accounting for its qualifying units and incompatible selections. Defer the check when an unresolved assignment could affect the reward pool. Enumerate legal alternatives so local assignment order cannot hide the optimum.
4. **Explore order choices.** After fixing item assignments, compute eligibility at the actual item subtotal. Explore compatible order combinations. Evaluate complete candidates using the exact integer allocation and compare them against the incumbent.

**Safe pruning.** Bound achievable savings by the sum of fixed savings and safe upper bounds for every unresolved item application and every order rule that can contribute. Count selected but unresolved savings in the upper bound. Repeated applications need a bound covering their remaining possible repetitions. Gross eligible price is a safe ceiling for a percentage base that can only decrease. Declared caps and available gross capacity are useful ceilings for fixed and bundle offers. Overestimating by counting conflicts is safe. Saturate the sum at gross cart value to get a lower bound on achievable price. Prune only when that price is **strictly higher** than the incumbent.

For example, a $100 cart eligible for stackable $10 and $15 order offers can reach $75. Bounding the remainder by $15 alone produces a lower bound of $85 and would prune the winner if the incumbent were $80.

**Deterministic winner.** Compare the actual total, then sorted lists of applied rules by priority descending and rule ID ascending, then canonical line/unit assignments. If one rule list is a prefix of another, prefer the shorter list. Exclude applications with zero effective saving from the applied-rule list. Derive the trace in a fixed traversal order.

**Work limits.** Cover filtering, lazy assignment generation, search, and settlement with an initial 35 ms calculation deadline. Count deterministic work units for search nodes and assignment-generation steps against an initial 200,000-unit budget. If optimality is still unproven, return `503 search_budget_exceeded`. Replay uses the saved semantics and work budget with a separate 2 s deadline. Keep these limits distinct from the 50 ms end-to-end p95 target. Dense overlap and large quantities can still exhaust the budget. Decomposition, memoization, and solver integration are deferred until correctness tests and profiling justify them.

## 3. Stable trace and exact refunds

The stable trace contains the rule version, totals, applied rule IDs, affected units, actual savings, and rejection reasons. Distinguish ineligibility (`threshold_not_met`, `limit_used`) from exclusion (`exclusive_with`, `unit_conflict`) and a valid alternative losing on total or tie-break. Use deterministic reason precedence when several reasons are true. Keep generated quote IDs, timing, and replica IDs outside the canonical trace and hash. Index misses can be grouped by reason with sorted rule IDs.

For every chosen rule:

1. Cap its actual saving to the eligible remaining balance. Assign item savings to their units and spread bundle savings over its component units.
2. For order savings, weight the split by the **remaining balances of eligible lines**. Allocate floor shares first. Give leftover cents to the largest remainders, breaking ties in favor of the last eligible line in original order.
3. Split each line share over its remaining eligible unit balances by the same method, with stable unit tie order. Subtract the allocations before handling the next rule. A zero saving needs no allocation.
4. Store each rule's exact allocation by line and unit. Check that every allocation sum equals its actual discount and every unit's combined discount fits its original price.

The Aptos $50 shirt-and-cap example prices at **$34** (two $8 shirt savings). The greedy free-cap combination prices at $40. A $10 discount across three $10 lines allocates **333, 333, 334** cents. Returning the last line refunds **666 cents**. For partial quantities, refund specific units using their stored paid amounts. Current offers and rounding play no part in a refund.

## 4. Verification and performance

| Check | Evidence |
|---|---|
| Golden carts | All 40 match expected totals, including the eight greedy traps. Record results for local fixtures independently of the official pack. |
| Algorithm comparison | Brute force is an independent exact oracle on small cases. Compare totals and tie winners with branch-and-bound, then compare work with pruning on/off. Report greedy's miss rate and price gap on the same fixtures. Include stacked order offers, post-item thresholds, conflicting bundles, and equal-price choices. |
| Stable trace | Price one fixed input 1,000 times across both replicas. Freeze rules, time, and customer facts. Compare totals and canonical trace hashes. |
| Publish and replay | Publish mid-load. Every quote has a single version. Replay 200 old quotes and verify totals and traces, including quotes past checkout expiry. |
| Concurrency and recovery | Redeem 200 distinct quotes and keys for one customer through both replicas. Check one committed claim and promoted order, and only one visit increment. Retry the winner and check the response. Run the [failure scenarios](../DESIGN.md#consistency-and-recovery). |
| Allocation properties | Use `pgregory.net/rapid` for exact sums, per-line and per-unit capacity, and refund conservation. Include two 1¢ lines with two 1¢ order discounts and overlapping refund requests. |
| Capacity | k6 constant arrival at **200 requests/sec**, with **500 active rules** and **30-line carts**. Report achieved successful throughput, dropped iterations, explicit errors by cause, and end-to-end p95 including quote persistence. Report representative and dense-overlap cases. A fast error response is not evidence of pricing throughput. |
| Profiling | If the target is missed, split time across rule filtering, assignment/search, allocation, and persistence. Capture a Go profile, identify the bottleneck, and document the proposed fix. |

The index reduces the work to rules that could affect the cart. Lazy generation, early constraint checks, and a valid incumbent avoid materializing every assignment. Their effect is measured against the same fixtures and workload. A cart with 30 lines can still contain more than 30 units or many overlapping rules.

## References

- Exact branching and safe upper bounds draw on Sandholm et al., *CABOB*, Management Science, 2005. [Paper](https://pubsonline.informs.org/doi/10.1287/mnsc.1040.0336)
- Configurable promotions, item-before-order rules, and persisted allocations informed the rule and money design. [Flipkart Commerce Cloud](https://docs.flipkartcommercecloud.com/docs/digital-commerce/promotions/docs/overview) · [Shopify discount combinations](https://help.shopify.com/en/manual/discounts/discount-combinations) · [Shopify discount allocation](https://shopify.dev/docs/api/admin-graphql/latest/objects/discountallocation)
- Checkout as the point where a marketing session finalizes informed the decision to claim on redemption. [Talon.One customer sessions](https://docs.talon.one/docs/dev/concepts/entities/customer-sessions)
- Largest-remainder ties to the last line and the $34 worked example follow the Aptos P3 brief.
