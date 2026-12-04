# ADR 0004: Exact branch-and-bound with explicit failure, never a silent heuristic

Status: accepted (phase 0)

## Context
Greedy is wrong on adversarial carts (the $34 example). Exact search is exponential in the worst case.

## Alternatives considered
- **Greedy by priority**: fast, but wrong on adversarial carts ($40 instead of $34).
- **Dynamic programming over unit counts**: exact for small structured cases, but the state space explodes with overlapping selectors, groups and stacking.
- **MILP solver (CBC, HiGHS)**: exact and robust, but adds a native dependency, non-deterministic tie handling and latency variance; kept as a future option behind the same interface.
- **Heuristic with a time limit returning the best found**: always answers, but may silently charge more than the lowest price — rejected.

## Decision
Exact B&B over per-unit state with safe bounds and lazy generation; unit classes, decomposition, memoization and dominance off by default behind flags, enabled only after oracle tests show identical totals and winners.

*Amended for phase 2:* unit classes moved from the base search to a flag (`opt.unitclass`). Units of one line start identical but diverge during search (different remaining balances and `pick` pool positions), so grouping them is only valid under a precondition that must be proven like the other optimizations. A 35 ms deadline and a 200k work budget; if optimality is unproven the API returns 503 search_budget_exceeded. Simulation before publish rejects rule sets that exceed the budget on the benchmark corpus.

## Consequences
Prices are always provably minimal or explicitly absent. Budget errors are a monitored metric; their rate is reported in the load report.
