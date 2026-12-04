# Phase 2: Pricing and optimization engine

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Exact best-price search over the generic slot model. Packages: `internal/pricing` (`optimizer`, `candidates`, `trace` split as code grows).

## Deliverables
- Unit classes (identical units on a line collapse), unit bitsets for consumption.
- Application generation per rule: fill slots lazily, `pick: cheapest` enforced with the deferred pool check, repeats.
- Greedy incumbent; branch-and-bound with safe upper bounds; prune only when strictly worse.
- Dominance pruning (skip an application dominated in saving and units), connected-component decomposition of independent rule groups, memoization of sub-problems keyed by remaining unit classes.
- Order stage: subtotal after item discounts, stackable/non-stackable order benefits.
- Deterministic tie-break: total, then applied-rule list in tie order (prefix shorter wins), then canonical unit assignment.
- Work budget + deadline; explicit `search_budget_exceeded`.
- **Independent brute-force oracle** (in `harness/oracle` or test-only) sharing no search code.

## Correctness acceptance
- $34 greedy trap passes; greedy result also reported.
- B&B = oracle (total and applied-rule list) on ≥ 10,000 seeded random carts covering every primitive, exclusivity, stacking and tiers.
- Pruning on/off give identical answers.
- 1,000 repeated runs identical.

## Latency / execution acceptance
- Representative 30-line, 500-rule cart: p95 < 5 ms, p99 < 10 ms.
- Dense-overlap adversarial set: measured and reported; cases above budget return the explicit error, never a wrong price.
- Work units vs wall time calibrated (ns per work unit) so the 200k budget maps to ≤ 35 ms.
- Effect of each optimisation (bound, dominance, decomposition, memoization) measured on/off and recorded.

## Prompt
Do Phase 2 from docs/phases/phase-2.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
