# Phase 2 — Pricing engine and algorithm comparison

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

## Goal and scope

Build the exact Go pricing engine in `internal/pricing`. Given a priced cart, a compiled rule version, and pinned evaluation facts, return the lowest valid total and the canonical promotion applications. Follow the Phase 0 pricing contract (`docs/ALGORITHM.md` §2–5), ADR 0004, ADR 0008, and the Phase 1 compiled-rule interfaces (`internal/rules`).

Compare five Go approaches and one external solver. Use depth-first branch-and-bound as the first production candidate. Select the production solver based on rule coverage, correctness, time to prove the optimum, proof rate, and memory.

Keep the production solver in `internal/pricing`, the alternatives in `harness/solvers/`, and the independent exhaustive oracle in `harness/oracle/`. Move the Phase 1 fixture generator out of `internal/rules/bench_test.go` (test files cannot be imported) into `harness/generator`, and have the Phase 1 benchmarks import it unchanged. Retire `internal/legacy/rules6` after its callers have migrated.

Carry forward the prototype's checked money helpers (`mulDiv` with 128-bit intermediates, `percentOf`, largest-remainder `allocate`). They have no tests yet: add property tests showing that nothing overflows at the documented limits, percentages round down, and allocations sum exactly (333/333/334).

## 1. Shared pricing contract

- Enforce the limits of **100 lines, 99 units per line, and 500 total units**. Return `cart_too_large` (HTTP 400) when a cart exceeds a limit.
- Give each unit a stable ID based on its line and position. Use per-unit state and bitsets covering all 500 units. Track unit claims, exclusivity groups, standalone rules, and repeat limits under the Phase 0 compatibility table.
- Generate legal assignments lazily. Enforce the documented `pick` pool and cheapest-free behavior. Keep qualifying and reward units distinct.
- Use checked integer minor-unit arithmetic. Apply non-stackable item discounts to gross prices, then stackable item discounts in tie order to remaining balances. Round percentage savings down.
- Evaluate Stage 3 requirements against the subtotal after the selected item discounts. Apply order savings in the documented order, capped at the remaining payable amount.
- Apply ADR 0008. Compare total first, then the characteristic vector in rule priority and ID order, then the canonical unit assignment. At equal totals, `[A, B]` wins over `[A]`.
- A rule omitted for zero effective savings leaves no unit claim, group occupancy, customer-limit claim, or change to a reward pool. Revalidate the resulting combination before accepting it.
- Every successful response contains a proven winner.
- Return winning applications, repeat counts, unit roles, actual savings, and rejection evidence for Phase 3. Carry forward each candidate's Stage 1 reason. Emit `no_matching_units` when the solver has established that an eligible rule has no legal assignment. Use `tie_break` only when an equal-price losing alternative is established. Use `worse_total` only when the best valid alternative containing the rule is shown to cost more. Otherwise use `not_selected` when no more specific reason is established (ALGORITHM §5).
- Phase 3 builds the serialized trace and line allocations. Search diagnostics stay outside the stable pricing result.

## 2. Algorithms to implement and compare

| Approach | Implementation and evidence |
|---|---|
| Greedy | Select legal applications in a documented, deterministic order. Use its best valid result to seed branch-and-bound. Measure response time, miss rate, and extra cents paid versus the known optimum. |
| Exhaustive enumeration | Build an independent small-cart oracle. Enumerate legal combinations and evaluate totals and tie-breaks with independent search and settlement logic. |
| Memoized dynamic programming | Implement a separate Go solver in `harness/solvers/dp` (distinct from the `opt.memo` flag inside branch-and-bound). Cache equivalent states that preserve all future pricing decisions, including relevant unit balances, claims, slot assignments, exclusivity, repeat counts, and threshold inputs. Report supported rules, states, cache hits, and memory. |
| Depth-first branch-and-bound | Use the per-unit baseline, lazy application generation, a valid greedy incumbent (or the undiscounted cart when greedy fails), and safe savings bounds. Measure applications generated, nodes visited, and branches pruned. |
| Best-first branch-and-bound | Use the same branching, bounds, and tie-break. Explore the state with the best optimistic price first using a stable priority queue and a memory cap. Measure time to proof and peak frontier size. |
| CP-SAT | Build a harness-only integer model. Start with fixed-saving applications and unit/group conflicts. Extend coverage when exact semantics can be encoded. Prove the optimal price first, then apply ADR 0008 through successive objectives or equivalent constraints. Distinguish a proven price from a proven canonical winner. Record model-build time, solve time, worker settings, and unsupported cases. |

Production pricing stays in Go without a native solver dependency or an external solver process.

### Complexity analysis

Derive bounds for the actual implementations. State how cart units, eligible rules, repeat limits, and overlap affect application generation and evaluation. Include work done before the first search node.

| Approach | Analysis to record |
|---|---|
| Greedy | Count generated applications, scoring passes, sort cost, and rescans after each selection. Report the storage used by the implementation. |
| Exhaustive | For `A` concrete binary include/skip choices, up to `2^A` subsets, plus generation and settlement costs. If repeats are represented by separate branching choices, include them explicitly in the bound. |
| Memoized DP | Bound time by the reachable states, transitions explored, and cost per transition. Bound memory by state count and bytes per stored state. A remaining-unit mask alone may omit state needed by later rules. |
| Depth-first branch-and-bound | Worst-case search remains exponential. Report visited nodes and per-node work. Account for the active search path, retained candidate data, and working state in memory. |
| Best-first branch-and-bound | Include search work and priority-queue operations. Memory depends on peak pending states and bytes per state, subject to the configured cap. |
| CP-SAT | Report model variables, constraints, build time, and solver memory. Record search effort and proof status for the encoded model. |

The general pricing problem contains weighted set packing with conflicts. A polynomial-time exact algorithm for that general case would imply P = NP. Label fitted curves as **observed scaling on the tested fixtures**.

## 3. Exactness, safeguards, and replay

- Bound achievable savings by fixed savings plus safe ceilings on unresolved item and order savings. Include all order discounts that could stack. For non-monotonic tiers, use a safe maximum over reachable subtotals or a conservative cap; ALGORITHM §4 (Bound) proves the order term for schema v1.
- Prune only when a branch's best possible total is strictly worse than the incumbent. Keep branches that could win an equal-price tie.
- Keep unit compression (`opt.unitclass`), dominance (`opt.dominance`), decomposition (`opt.decompose`), and memoization inside branch-and-bound (`opt.memo`) behind flags that default off. Document each precondition and why the optimization preserves feasibility, the total, and the canonical tie-break (ALGORITHM §4).
- Enforce **35 ms and 200,000 work units as separate guards** for the production candidate. Count filtering, greedy initialization, assignment generation, search, and evaluation. Check elapsed time at bounded intervals. If a guard is reached before the winner is proven, return `503 search_budget_exceeded`.
- Record `search_version` and the work budget for replay. The search version determines traversal, effective optimization settings, and work accounting. Replay uses the recorded settings with its configured **2 s** deadline.

## 4. Correctness acceptance

- [ ] The Aptos example returns **$34** with exact search and **$40** with greedy.
- [ ] Production branch-and-bound matches the independent oracle on **at least 10,000 seeded small carts**. Compare total, applied rule IDs and counts, and canonical unit assignments.
- [ ] Each other exact approach matches the oracle on the cases it supports. Report unsupported cases and results returned without proof.
- [ ] Fixtures cover every supported benefit and pick strategy, qualifier slots, `cart.qty` eligibility, cheapest-free conflicts, unequal balances on same-line units, non-monotonic tiers, stacked order discounts, repeats, exclusivity, standalone rules, and ties.
- [ ] The $100 threshold counterexample selects **$65**. A $5 item discount preserves a $30 offer with a $95 threshold. A $10 item discount misses it and yields $90.
- [ ] A zero-saving rule cannot leave a claim, occupy an exclusivity group, or change another offer's reward pool after omission.
- [ ] Tests cover cart limits, a bitset word boundary, budget exhaustion during generation and search, and evidence-based rejection reasons (`no_matching_units`, `worse_total`, `tie_break`, `not_selected`).
- [ ] Money-helper property tests pass: no overflow at the limits, percentages round down, allocations sum exactly.
- [ ] Pruning on and off return the same winner. Each enabled optimization matches the per-unit baseline and oracle, with its precondition exercised on at least **2,000 seeded carts**. Run **1,000 identical evaluations** under the same pinned inputs and settings and verify identical successful results.

## 5. Scaling and latency comparison

- [ ] Use shared fixed-seed fixtures from `harness/generator`, including small oracle-verified carts, representative **30-line carts with 500 active rules**, and dense-overlap and adversarial carts.
- [ ] Vary one dimension at a time. Sweep **5, 10, 30, 60, and 100 lines**, **50, 200, 500, 1,000, and 2,000 rules**, and overlap targets of **1, 3, 10, and 20 matches per line**. Record actual matches, units, and generated applications. Record sweep points that hit the time or memory cap.
- [ ] Under matched hardware, CPU allocation, and wall-clock budgets, record proof rate, successful solve latency, stop reasons, and memory. Include CP-SAT model preparation and tie-break work in comparison timing.
- [ ] Count deadline and memory failures in the proof rate. Report latency percentiles among completed proofs with that denominator visible. If fewer than 95% of supported attempts prove the winner within the budget, report that **p95 time to proof was not reached within budget**.
- [ ] Measure peak memory in a separate instrumented run. Sample Go heap usage during the solve and report the observed peak. Record peak DP states, peak best-first frontier, and CP-SAT child-process peak RSS. Report `B/op` as allocation volume.
- [ ] Measure the relationship between work units and wall time across workloads for the production candidate. Both guards remain enforced.
- [ ] The production candidate targets **solver p95 below 5 ms and p99 below 10 ms** on representative carts, from candidate filtering through winner selection. Report proof rate alongside latency. Its Go benchmarks report `ns/op`, `B/op`, and `allocs/op` and run in `scripts/verify.sh`.
- [ ] Phase 8 verifies **end-to-end p95 below 50 ms at 200 requests/sec, 500 active rules, and 30-line carts**, including quote persistence.

## 6. Reproducible evidence and baseline

`scripts/compare-solvers.sh <label>` runs the fixed-seed fixtures and writes `docs/results/<label>/solvers/`.

| File | Contents |
|---|---|
| `runs.csv` | Solver, fixture, seed, sweep point, run mode, result status, stop reason, total, elapsed time, and solver-specific counters |
| `summary.csv` | Supported attempts, unsupported cases, proof rate, latency percentiles, and memory measurements per solver and point |
| `complexity.md` | Derived bounds, assumptions, and interpretation of observed scaling |
| `*.svg` | Time to proof, proof rate, and memory across the three sweeps |
| `env.txt` | Commit, hardware, Go and solver versions, fixtures, seeds, CPU and concurrency settings, and budgets |

Use a deterministic work-budget run to verify reproducible Go solver outcomes. Use separate wall-clock runs for latency and proof rates. Wall-clock cutoffs can vary across runs even with the same seeds. Join memory samples to their fixture and solver settings without including instrumentation overhead in latency measurements.

Use `docs/results/baseline/solvers/` for regression comparisons on matching hardware, fixtures, and settings. The script exits non-zero and marks the result **unconfirmed** when the production solver's proof rate drops, or its p95 latency or peak memory rises above **20%** at a comparable point. Confirm or clear it with repeat runs before changing code or the baseline.

Record the production decision in **ADR 0009** and link the stored evidence. If the selected solver changes the original decision, update ADR 0004 and `docs/ALGORITHM.md` to match.

## Prompt

Implement Phase 2 using this file and the Phase 0 and Phase 1 contracts. Verify the production candidate against the oracle, run the comparisons, and write ADR 0009. Run `scripts/compare-solvers.sh phase-2` and `scripts/verify.sh phase-2` before promoting any baseline. Use `--set-baseline` only after the checks pass and the results are reviewed. The project owner records the commit hash.

## Result

Record the implemented approaches, supported rule coverage, oracle and correctness results, complexity analysis, scaling plots, peak memory, unmet targets, production solver decision, and commit hash. Link the stored comparison in `docs/results/phase-2/solvers/`.

### Interim: production candidate (Phase 2 still open)

Status: production branch-and-bound, DP, best-first and CP-SAT done; matched 35 ms comparison stored in `docs/results/phase-2/solvers/` and the 1 s CP-SAT stress spot check in `docs/results/phase-2-stress/solvers/`; [ADR 0009](../decisions/0009-production-solver.md) selects search v3 (proved 429/640 carts within 35 ms against 365 for best-first v2, 364 for DFS v2, 122 for CP-SAT, 80 for DP; no solver proved a cart v3 did not). `scripts/verify.sh phase-2` passed (gofmt, vet, schema, race tests with `TEST_TIMEOUT=30m` since the oracle sweep takes 686 s under `-race`, 60 s fuzz, benchmarks with no regression over 20 % against the Phase 1 baseline); raw results in `docs/results/phase-2/`. `BenchmarkPrice` representative v3 (200 carts, 6 runs): 198/200 proved; over all attempts p50 0.06 ms, p95 1.92–1.93 ms, p99 6.24–6.44 ms; 0.38 ms/op, 178 KB/op. Target p95 < 5 ms met. The regression baseline was not promoted to Phase 2 (owner's decision). Measured on one development machine with `go test -bench BenchmarkPrice` and `TestDecomposeMatchesJoint` (not yet a stored `compare-solvers.sh` run).

- **Exactness.** Search versions 1, 2 (unit classes) and 3 (decomposition) match the exhaustive oracle on 18,000 seeded small carts (10,000 general + 8,000 separable), comparing totals, winners, canonical unit assignments and rejection reasons, with pruning on and off; 2,905 carts ran decomposed. On the 200 representative carts, v2 proves 164 within the default budget and v3 returns an identical result on all 164; v3 proves 198.
- **Order bound.** The search uses a lower bound on the payable total over the reachable subtotal range, never an upper bound on order savings at one subtotal (ALGORITHM §4 Bound; `TestOrderLowerBound`).
- **Representative corpus, v3** (200 carts, 30 lines, 500 rules): proof rate 198/200. Latency over all 200 attempts p50 0.08 ms, p95 2.5 ms, p99 6.9 ms; over the 198 proven carts p50 0.08 ms, p95 1.5 ms, p99 6.2 ms. Target (p95 < 5 ms, p99 < 10 ms) met on this machine.
- **Dense and adversarial corpora: unmet.** No cart in either corpus was proven within the work budget under any search version. Dense carts form one component of ~50 rules (a cart-wide exclusivity group and shared drinks couple every category), so decomposition does not apply. This is a real limitation, reported as such. Group-aware decomposition is deferred until the solver comparison is done; it is prioritised if carts with that much overlap are common in the intended workload.
- **Guards.** Work units are charged per rule scanned by the bound; the highest observed cost is 140 ns per work unit (an observation, not a guarantee), and the 35 ms deadline stays an independent guard.
- **Default.** New quotes use search version 3 (`DefaultSearchVersion`); every quote records its version and replay runs the recorded one.
- **Memoized DP** (`harness/solvers/dp`). Exact, no bound: rules in evaluation order, memo keyed by free units, pending pick obligations, balances of units a stackable rule can touch, groups and standalone state, item savings so far and the chosen rules' requires range. Matches the oracle on 59,913 seeded carts (50,000 general + 10,000 separable; 87 too large for the oracle), comparing totals, winners and canonical assignments; supported coverage is the full schema v1 item and order semantics (no reasons). Because the saving is part of the key, hits are rare (34,801 hits over 385,068 states on those carts). Preliminary scaling on the representative corpus (10 carts per point, 2 s deadline, 1,000,000-state cap): all proved up to 10 lines (≤ 4,429 states, ≤ 26 ms), 9/10 at 15 lines (up to 216,513 states, 1.3 s), 3/10 at 20 lines, 0/10 at 30 lines; none of the 30-line carts within 35 ms. The stored sweep comes with `compare-solvers.sh`.
- **Best-first branch-and-bound** (`harness/solvers/bestfirst`, traversal in `internal/pricing/bestfirst.go`, not used in production). Same branching, generator, bounds and ADR 0008 winner as the depth-first search; only the traversal differs: a binary heap ordered by (lower bound, push sequence), so the queue is stable and runs are deterministic; a frontier cap (default 1,000,000 open nodes) as the memory guard. A node stores its path as a persistent list of decisions and is rebuilt by replaying the path with the production apply functions, so memory is one decision record per node rather than a full state copy. Matches the oracle on 11,986 seeded carts (totals, winners, assignments, rejection reasons) under v1, v2 and v2 without pruning. On 200 carts per corpus with the default work budget, search v2 without decomposition: representative 165/200 proved (depth-first v2: 164), p50 0.15 ms, p95 3.0 ms, max 8.3 ms (depth-first v2: 0.10 / 1.7 / 7.1 ms), peak frontier 8,804 on proven carts and 46,865 on any cart; dense and adversarial 0/200 (as depth-first), peak frontier up to 7,999. Expanding the smallest bound first proves one extra cart but costs about 1.8× at p95 in path replay; it does not help the overlap-heavy corpora, where the bound, not the traversal, is the limit. Supporting refactor in `search.go` (no behaviour change: oracle, golden and benchmarks unchanged): the bound computations are split out as `nsLB`/`stLB`, the pick check before the stackable stage as `enterST`, and `split` now derives run boundaries from the chosen units alone so a replayed decision splits identically.
- **CP-SAT** (`harness/solvers/cpsat`; OR-Tools 9.15 in a Python child process, `scripts/cpsat-setup.sh` makes the gitignored venv; production keeps no solver dependency). Line-count integer model: per rule applications and units per slot and line, unit capacity, pick slots as "every pool line before the used one is fully held by others or this slot", meal-deal bundles as per-pair counts from cumulative slot counts (application *a* pairs the *a*-th unit of each slot, so each pair's saving and largest-remainder split are constants), stackable qty-1 rules as counts per (line, balance class, set of stackable rules applied) with constant balances, stage-3 ranges, groups, standalone, and the order stage with percent floors and min-with-payable caps. Objectives in sequence: minimise the total (**proven price**), then ADR 0008 by further proven-optimal solves (chosen rules in tie order, 50 per solve with power-of-two weights; then per rule count and unit regions in position order) (**proven canonical winner**). Unsupported cases are refused by kind, never approximated: other stackable shapes, multi-target rules mixing zero and positive savings, other bundles whose applications may not save. Coverage: every cart of all three corpora; 1,685 of 2,494 seeded small carts (774 refused for stackable shape, 35 for mixed savings), where price, winner and canonical assignment equal the oracle's on all 1,685; on 270 corpus carts of 4–12 lines, equal to production on all 176 that both proved, and CP-SAT proved 84 more that production did not (dense and adversarial), production 1 that CP-SAT did not. Full-size corpora, 20 carts, 5 s limit (8 workers; 1 worker in brackets): representative price proven 19/20, p50 6 ms (4 ms), winner proven 19/20 (18/20), p50 143 ms (56 ms), max 2.4 s; dense price proven 2/20 (1/20), winner 0/20; adversarial 0/20. Up to 2,170 variables and 1,614 constraints; child peak RSS 168–218 MiB with 8 workers, 82 MiB with 1. The successive tie-break solves dominate time to a proven winner; the price alone is fast on representative carts.
