# Phase 2 — Pricing engine and algorithm comparison

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

## Goal and scope

Build the exact Go pricing engine in `internal/pricing`. Given a priced cart, a compiled rule version, and pinned evaluation facts, return the lowest valid total and the canonical promotion applications. Use the Phase 0 pricing contract (`docs/ALGORITHM.md` §2–5), ADR 0004, ADR 0008, and the Phase 1 compiled rules (`internal/rules`).

Compare five Go approaches and one external solver in the harness. Use depth-first branch-and-bound as the first production candidate. Make the final choice using correctness, supported rule coverage, latency, memory, and the rate at which each solver proves the optimum within budget.

**Code locations.** The production solver lives in `internal/pricing`. The other approaches live in `harness/solvers/<name>` and the exhaustive oracle in `harness/oracle`, so solvers that lose never ship in the pricing package. This phase replaces the prototype draft in `internal/pricing`: keep its checked money helpers (`mulDiv` with 128-bit intermediates, `percentOf`, largest-remainder `allocate`), which have no tests yet, and add them: property tests that nothing overflows at the documented limits, percentages round down, and allocations sum exactly (333/333/334). Delete `internal/legacy/rules6` once nothing imports it.

## 1. Shared pricing contract

- Enforce the cart limits of **100 lines, 99 units per line, and 500 total units**; return `cart_too_large` (HTTP 400) when a cart exceeds one. Use stable per-unit IDs (line, position) in the baseline, with consumption bitsets covering all 500 units. Track unit claims, exclusivity, standalone rules, and repeat limits using the Phase 0 compatibility table.
- Generate legal applications lazily. Enforce the cheapest-free reward pool and keep qualifying and reward units distinct. Evaluate item discounts with checked integer arithmetic and the documented rounding and stacking order: non-stackable discounts on gross unit prices, then stackable discounts in tie order on remaining balances, percentages rounded down.
- Evaluate stage-3 conditions and order thresholds on the subtotal after the selected item discounts. Calculate actual order savings in the documented order and cap them at the remaining payable amount.
- Apply ADR 0008 consistently. Compare total first, then the characteristic vector in rule priority and ID order, then the canonical unit assignment. At equal totals, `[A, B]` beats `[A]` under this tie-break. A rule with zero effective saving is not chosen: it cannot decide a tie and claims no customer limit.
- Return the winning applications, repeat counts, unit roles, and actual savings for Phase 3. Carry forward stage-1 rejection reasons, and emit `no_matching_units` when the solver has established that an eligible rule has no legal unit assignment. Use `tie_break` only when an equal-price alternative was established, and `worse_total` only when the best valid alternative containing the rule was shown to cost more. Otherwise use `not_selected` (ALGORITHM §5).
- Every successful response contains a proven winner. Phase 3 builds the serialized trace and line allocations; search diagnostics stay outside the stable pricing result.

## 2. Algorithms to implement and compare

| Approach | Implementation and evidence |
|---|---|
| Greedy | Select valid applications in a documented, deterministic order. Use the result as an incumbent for branch-and-bound. Measure miss rate and how many extra cents customers would pay. |
| Exhaustive enumeration | Build an independent small-cart oracle (for example ≤ 8 units and ≤ 6 candidate rules) in `harness/oracle`. Enumerate legal applications and evaluate their totals and ties independently of production search, pruning, bounds, and settlement code. It may use the Phase 1 matcher and stage-1 evaluation, which are already verified against an independent tree evaluator. |
| Memoized dynamic programming | A separate solver in `harness/solvers/dp`, not the `opt.memo` flag inside branch-and-bound. Cache equivalent subproblems. The state must preserve all facts that affect future decisions, including relevant unit balances, claims, slot assignments, exclusivity, repeat counts, and threshold inputs. Document which rule combinations the DP implementation supports. Report cache hits, states, and peak memory. |
| Depth-first branch-and-bound | Use the per-unit baseline, a valid greedy incumbent (or the undiscounted cart when greedy fails), lazy assignment generation, and a safe savings bound. Measure nodes, generated assignments, and pruning. |
| Best-first branch-and-bound | Use the same branching, bounds, and tie-break as depth-first search. Expand the state with the best optimistic price first, with a stable queue order and a memory limit. Measure whether it proves optimality sooner and how large the queue becomes. |
| CP-SAT | Build an independent integer model in a harness-only adapter. Start with fixed-saving applications and unit/group conflicts, then extend coverage where the model can encode the exact cart semantics. Record unsupported cases, model-build time, solve time, and proof status. Verify the project tie-break separately when needed. |

### Complexity analysis

For each approach, state and justify its worst-case time and space in terms of *k* candidate rules after stage 1, *n* cart units, *b* legal applications per rule, *g* exclusivity groups, *r* the largest `repeat.max`, and *S* the number of distinct reachable item subtotals. Then check it against the scaling measurements in §5. Starting points, to be confirmed or corrected:

| Approach | Time (worst case) | Space | Why it matters |
|---|---|---|---|
| Greedy | about *k · n* log *n* | *O(n + k)* | Fast and small, but not exact |
| Exhaustive | *O(∏ (bᵢ + 1))*, exponential in *k* | *O(k + n)*: one path | Reference only; small carts |
| Memoized DP | *O(states × b)*; states up to 2ⁿ unit subsets × groups × repeat counts × *S* | *O(states)*: every state is stored | Trades memory for time; feasible only when states stay few |
| Depth-first B&B | *O(b^k)* unpruned; pruning reduces it in practice | *O(k · n)*: linear, one path at a time | Bounded memory, which suits a latency-bound service |
| Best-first B&B | *O(b^k)* unpruned | *O(b^k)*: the frontier is stored | May prove sooner, but needs the memory cap |
| CP-SAT | exponential (the problem is NP-hard); depends on the solver's search | model size *O(k · b + n)* plus solver state | Comparison only |

The problem is weighted set packing with conflicts, which is NP-hard (ALGORITHM §4), so no exact approach is polynomial in the worst case. The comparison decides which one is fastest and smallest on the carts that actually occur, and how each degrades.

**CP-SAT is for comparison only and is ineligible as the production solver.** Pricing must stay pure Go with no native library or external process, multi-threaded CP-SAT is not deterministic enough for exact replay, and it cannot express the ADR 0008 tie-break directly. Its dependency stays out of the production module: use a separate harness module or a script that reads exported fixtures.

## 3. Exactness, safeguards, and replay

- Bound achievable savings by the fixed savings and safe ceilings on all unresolved item and stackable order savings. For non-monotonic tiers, bound savings across reachable subtotals or use a conservative cap; ALGORITHM §4 (Bound) proves the order term for schema v1. Prune only when the branch cannot match the incumbent total. Continue checking branches that can win an equal-price tie.
- Keep unit compression (`opt.unitclass`), dominance (`opt.dominance`), decomposition (`opt.decompose`), and additional memoization (`opt.memo`) disabled in the production baseline until their preconditions are documented and their results match the baseline and oracle. Same-line units can have different remaining balances, and a larger item discount can remove eligibility for an order offer.
- Enforce the **35 ms deadline and 200,000-work-unit guard separately** for the production candidate. Include greedy initialization, candidate generation, search, and evaluation. Check elapsed time at bounded intervals. Return `503 search_budget_exceeded` when a limit is reached before the winner is proven.
- Version the deterministic search settings, traversal order, and work accounting as `search_version` (ALGORITHM §1). Replay uses the recorded `search_version` and work budget with its configured replay deadline (2 s).

## 4. Correctness and comparison acceptance

- [ ] The worked example returns **$34** with exact search and **$40** with greedy.
- [ ] Production branch-and-bound matches the independent oracle on **at least 10,000 seeded small carts**. Compare final total, rule IDs and repeat counts, and canonical unit assignments.
- [ ] Each other exact approach matches the oracle on the cases it supports. Unsupported cases and budget failures appear in the report. A feasible result without proof is recorded separately from a proven optimum.
- [ ] Fixtures cover every benefit type (`percent_off`, `amount_off`, `unit_price`, `bundle_price`, `order_percent_off`, `order_amount_off`), every pick strategy (`any`, `cheapest`, `most_expensive`), order rules with qualifier slots, `cart.qty` eligibility, cheapest-free conflicts, unequal balances on same-line units, stacked order discounts, non-monotonic tiers, spend thresholds, repeats, exclusivity, standalone rules, zero-saving rules, and ties. Test both budget exhaustion during candidate generation and exhaustion during search.
- [ ] Post-item threshold: on a $100 cart, a $5 item discount preserves a $30 offer with a $95 threshold and yields **$65**; a $10 item discount misses it and yields **$90**. The solver picks $65.
- [ ] Tests cover cart limits (`cart_too_large`), a cart crossing a 64-unit bitset word, and deterministic work-budget behavior under the same search settings.
- [ ] Rejection reasons reflect available evidence (`no_matching_units`, `worse_total`, `tie_break`, `not_selected`).
- [ ] Each optimization that is enabled (`opt.unitclass`, `opt.dominance`, `opt.decompose`, `opt.memo`) matches the per-unit baseline and the oracle on its own, with its precondition exercised on at least 2,000 of the seeded carts. An optimization without that evidence stays off.
- [ ] Pruning on and off produce the same winner. Run **1,000 identical evaluations** under the same inputs and search settings, each far below the deadline, and verify identical successful results.

## 5. Latency and production solver selection

- [ ] Run all approaches on the same overlapping sets of fixtures. Use small oracle-verified carts, representative **30-line carts with 500 active rules**, and dense-overlap and adversarial cases (ALGORITHM §4 corpora). Move the Phase 1 fixture generator out of `internal/rules/bench_test.go` (test files cannot be imported) into `harness/generator`, have the Phase 1 benchmarks import it unchanged, and extend it with fixed seeds for carts and the dense-overlap and adversarial corpora. Keep hardware, CPU allocation, seeds, and concurrency comparable.
- [ ] **Scaling sweeps.** Run every approach while varying one dimension at a time from the representative point (30 lines, 500 rules): cart size 5, 10, 30, 60 and 100 lines; rule count 50, 200, 500, 1,000 and 2,000; overlap density 1, 3, 10 and 20 matching rules per line. Record time to a proven winner (median and p95), proof rate, and peak memory at each point. Plot them in `docs/results/phase-2/` and fit the observed growth (linear, polynomial or exponential, with its exponent or base). Confirm or correct the complexity table in §2. Stop a sweep at the point where an approach exceeds the budget or its memory cap, and report that point.
- [ ] **Stored, reproducible comparison.** `scripts/compare-solvers.sh <label>` runs every approach, CP-SAT included through its separate harness module, on the fixed-seed fixtures and every sweep point, and writes `docs/results/<label>/solvers/`:

  | File | Contents |
  |---|---|
  | `runs.csv` | One row per solve: approach, workload, sweep dimension and value, seed, proven (yes/no), total, time, nodes or states, peak heap, error |
  | `summary.csv` | Per approach and point: median and p95 time to a proven winner, proof rate, peak memory, fitted growth |
  | `complexity.md` | The confirmed complexity table, theory next to measured growth |
  | `*.svg` | Time and peak memory against cart size, rule count and overlap density |
  | `env.txt` | Machine, Go version, CP-SAT version, seeds, settings |

  The figures in this file and in ADR 0009 are taken from these files and cite them. Re-running the script with the same seeds reproduces every total and proof status; only timings vary.
- [ ] **Comparison over time.** The script compares a new run with the stored baseline (`docs/results/baseline/solvers/`) and fails when the production solver's proof rate drops, or its p95 time or peak memory grows by more than 20 % at any sweep point. Phase 2 ends by setting that baseline.
- [ ] **Peak memory.** Measure the peak live heap per solve from `runtime.MemStats` (`HeapInuse`, sampled after a forced GC) or a heap profile, not only `B/op`, which counts allocations rather than the peak. Report peak heap for DP states and the best-first queue in particular.
- [ ] Compare time to a proven winner under the same wall-clock budget. Report proof rate, errors, p50/p95/p99, and memory. Include nodes or DP states where meaningful. Report the greedy price gap against known optima. Include model preparation in the CP-SAT timing.
- [ ] The Go production candidate targets **solver p95 below 5 ms and p99 below 10 ms** on the representative workload, from filtering compiled candidates through selecting the winner. Report latency together with successful exact solves and budget errors.
- [ ] Measure the relationship between work units and wall time across workloads. Both guards remain enforced.
- [ ] Record hardware, Go version, fixture seeds, concurrency, and sample counts. Report `ns/op`, `B/op`, and `allocs/op` from Go benchmarks and percentiles from per-operation samples.
- [ ] Record the selected production solver and why it won in **ADR 0009**, using both the complexity table and the measured scaling curves. A specialized DP path is eligible only if its supported inputs can be identified reliably and its outputs match the full solver. If the choice is not depth-first branch-and-bound, amend ADR 0004 and ALGORITHM §4 to match.
- [ ] Phase 8 verifies the separate **end-to-end p95 below 50 ms** target at **200 requests/sec, 500 active rules, and 30-line carts**, including quote persistence.

## Prompt

Implement Phase 2 using this file, the Phase 0 pricing contract, and the Phase 1 compiled rules. Build the production candidate first and verify it against the oracle, then implement and compare the other approaches on the same fixtures, write ADR 0009, and record the results in this file and `docs/PHASES.md`. Finish with `scripts/compare-solvers.sh phase-2 --set-baseline` and `scripts/verify.sh phase-2`: the latter must show no regression against the Phase 1 baseline, then set the new baseline with `--set-baseline`. The project owner commits and adds the commit hash.

## Result

Record the implemented approaches, the stored comparison (`docs/results/phase-2/solvers/`), the confirmed complexity table, the scaling curves with fitted growth, peak memory, model coverage, oracle results, benchmark setup and measurements, production solver decision, unmet targets, and the commit hash (added by the project owner after committing).
