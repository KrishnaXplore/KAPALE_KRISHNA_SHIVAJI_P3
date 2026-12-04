# Phase 3: Monetary correctness

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Exact money for every unit. Package: `internal/pricing` (allocation) and `internal/money` if it grows.

## Deliverables
- Checked integer arithmetic with 128-bit intermediates; basis points; round-down for percentages.
- Item savings assigned to their units; bundle savings spread over components; order savings over remaining line balances, then units — largest remainder, ties to the last line.
- Per-unit stored allocations; refunds of specific units from stored paid amounts.
- Canonical trace: version, totals, applied rules, units, savings, rejected rules with reason precedence; trace hash.

## Correctness acceptance
- Money invariants M1–M6 (docs/ALGORITHM.md §5) as `rapid` properties and in the invariant checker.
- 333 / 333 / 334 and refund 666 exactly.
- Property tests (`pgregory.net/rapid`): allocations sum exactly, no unit below zero, refunds conserve money, two 1¢ lines with two 1¢ discounts.
- Overflow tests at the published limits.
- Trace hash identical across 1,000 runs and both replicas.

## Latency / execution acceptance
- Allocation + trace for a 30-line cart: p99 < 1 ms, allocations bounded.
- Trace built from the winner only; no per-candidate trace work during search.

## Prompt
Do Phase 3 from docs/phases/phase-3.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
