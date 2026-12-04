# ADR 0004: Exact branch-and-bound with explicit failure, never a silent heuristic

Status: accepted (phase 0)

## Context
Greedy is wrong on adversarial carts (the $34 example). Exact search is exponential in the worst case.

## Decision
Exact B&B with safe bounds, unit classes, lazy generation, decomposition, memoization and dominance where valid. A 35 ms deadline and a 200k work budget; if optimality is unproven the API returns 503 search_budget_exceeded. Simulation before publish rejects rule sets that exceed the budget on the benchmark corpus.

## Consequences
Prices are always provably minimal or explicitly absent. Budget errors are a monitored metric; their rate is reported in the load report.
