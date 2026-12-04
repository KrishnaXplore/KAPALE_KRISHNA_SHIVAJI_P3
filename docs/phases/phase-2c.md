# Phase 2c: Checkout + refunds

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Time budget** | 2 h |
| **Result / commit** | — |

## Scope
Customer lock, claims, 409 revised quote, idempotency, unit refunds

## Done when
200-way race: exactly 1 promoted order; no double refund

## Prompt
Phase 2c. Read DESIGN.md (Checkout; Refund). Build internal/checkout. Test the 200-way race (distinct quotes and keys), retries and overlapping refunds. Commit, report briefly.

## Result
_Fill in after the phase passes: files changed, test result, commit hash, anything deferred._
