# ADR 0009: Depth-first branch-and-bound with decomposition (search v3) is the production solver

Status: accepted (phase 2)

## Context
Phase 2 built four exact approaches on the same pricing contract: production depth-first branch-and-bound (search v2 and v3), best-first branch-and-bound (v2 bounds, different traversal), memoized DP and CP-SAT (OR-Tools, child process). Greedy only shows the price gap and brute force only checks exactness on small carts, so neither was swept. The production choice needs a matched run: same carts, same machine, same 35 ms deadline, single-threaded solvers (CP-SAT 1 worker), CP-SAT model preparation and tie-break solves counted in its time.

## Evidence
`scripts/compare-solvers.sh` on an Apple M4, 16 GiB (env.txt in each directory):

- **Matched 35 ms run**, `docs/results/phase-2/solvers/` (`SOLVERS=dfs-v3,dfs-v2,bestfirst,dp,cpsat MODES=wall-35ms`): 16 points × 40 carts. Go solvers keep the 200,000-unit work budget, as in service.
- **1 s stress spot check**, `docs/results/phase-2-stress/solvers/` (`SOLVERS=dfs-v3,cpsat MODES=wall-1s POINTS=fixture,matches=3,matches=10,matches=20`): 20 carts per point, no work budget.

Proven canonical winners within 35 ms, all 640 carts:

| Solver | Proved | Representative (30 lines, 500 rules) | p50 / p95 / max ms (proved) |
|---|---|---|---|
| DFS v3 (decomposition) | **429** | **40/40** | **0.12 / 3.7 / 6.2** |
| DFS v2 | 364 | 36/40 | 0.13 / 4.1 / 5.2 |
| Best-first v2 | 365 | 36/40 | 0.13 / 3.3 / 4.7 |
| CP-SAT (1 worker) | 122 | 6/40 | 32 / 34 / 34 |
| Memoized DP | 80 | 0/40 | — |

- **v3 is never beaten.** No cart was proved by any solver and not by v3. Wherever two solvers proved a cart, totals and winners were equal (the harness fails the run otherwise). v3 also scales best with cart size: 32/40 at 60 lines and 24/40 at 100 (v2 and best-first: 21 and 11), and 13/40 at 3 matches per category (best-first 1, v2 0).
- **Search order does not matter.** Best-first v2 against DFS v2 with the same bounds and budget: 365 against 364 proved; best-first proved one cart that DFS v2 did not and DFS v2 none that best-first did not. Best-first is a little faster at p95 on 30-line carts and slower at 60 and 100 lines. The bound, not the traversal, limits the search; decomposition (v3) is what proves more carts.
- **DP cannot serve 30-line carts.** It proves every cart up to 10 lines (p95 17 ms at 10 lines) and none at 30 lines or more within 35 ms.
- **CP-SAT is too slow for the deadline.** It proves the price fast on small carts (p50 1.9–3.4 ms) but the ADR 0008 tie-break solves dominate: 6–8/40 winners at the representative points, 35/40 at 10 lines, 0 at 60 lines or more. It proved the price on 5 carts v3 did not (4 at 100 lines, 1 at 3 matches) but never the winner, so it cannot answer those quotes either.
- **Stress (1 s):** neither solver proves any dense, adversarial, 10- or 20-match cart. At 3 matches per category v3 proves 11/20, CP-SAT 3/20, and CP-SAT proves nothing v3 misses. With a full second and no work budget, CP-SAT does not cover the overlap-heavy cases Go cannot.

## Decision
Production uses depth-first branch-and-bound with component decomposition, search version 3 (`pricing.SearchV3Decompose`, already `DefaultSearchVersion`), under the 35 ms deadline and the 200,000-unit work budget. ADR 0004 holds unchanged: exact, explicit `503 search_budget_exceeded` on budget exhaustion. Best-first, DP and CP-SAT stay in `harness/` as comparison and cross-check solvers; production takes no solver dependency.

## Deferred
Tighter bounds and group-aware decomposition are not started. The stress run shows no solver proves dense or adversarial carts, even CP-SAT with 1 s, so these are a property of the corpora's overlap, not of the solver choice. They are reopened only if carts with that much overlap prove common in the intended workload, where they would show as a rising `search_budget_exceeded` rate.

## Consequences
The stored 35 ms run is the comparison of record. Proof rate on overlap-heavy carts (3+ matches per category, dense, adversarial) remains an unmet target, reported as such in phase-2.md. The regression baseline (`docs/results/baseline/solvers/`) is promoted from a full `compare-solvers.sh phase-2` run only after `scripts/verify.sh phase-2` passes and the results are reviewed.
