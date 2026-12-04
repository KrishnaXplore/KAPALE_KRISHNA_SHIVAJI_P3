# Phase 5: Concurrency and redemption

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Checkout and refunds that are safe across branches and replicas. Package: `internal/checkout`.

## Deliverables
- Idempotency via the operations table (key + request fingerprint; stored response).
- Customer row lock (`INSERT … ON CONFLICT DO NOTHING`, then `SELECT … FOR UPDATE`), reprice at DB time with fresh facts, compare with the accepted quote; 409 with a revised quote and reason if it changed.
- Claims recorded per stable promotion ID; rolling customer limit; visit count increment; NOTIFY for replica fact caches (LISTEN before initial load).
- Refunds per unit with a unique unit key.

## Correctness acceptance
- 200 concurrent redeems for one customer across two replicas → exactly 1 promoted order; losers get revised prices with the reason in the trace.
- Retries return the original response; reused key with different input is rejected.
- Overlapping refunds never refund a unit twice.

## Latency / execution acceptance
- Redeem p95 < 30 ms uncontended; lock wait p95 reported under the 200-way race.
- Lock scope is one customer row; unrelated customers never wait on each other (measured).

## Prompt
Do Phase 5 from docs/phases/phase-5.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
