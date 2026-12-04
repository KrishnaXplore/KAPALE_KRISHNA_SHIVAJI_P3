# Phase 1b: Search

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Time budget** | 3 h |
| **Result / commit** | — |

## Scope
`internal/pricing`: greedy, brute force, branch-and-bound, tie order, **supporting every rule type** (percent, amount, bxgy, bundle, threshold, Nth visit, 30-day limit via facts)

## Done when
$34 trap passes; B&B = brute force on random small carts covering every rule type. ✓ checkpoint after greedy + brute force; ✓ after B&B

## Prompt
Phase 1b. Read docs/ALGORITHM.md §1–2. Build the search in internal/pricing supporting every rule type: greedy incumbent and brute-force oracle first (commit), then branch-and-bound and tie order (commit). Test the $34 trap, and B&B vs brute force on random small carts covering every rule type. Report briefly.

## Result
_Fill in after the phase passes: files changed, test result, commit hash, anything deferred._
