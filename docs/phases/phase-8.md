# Phase 8: System verification and performance

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Prove the system end to end. Directory: `harness/` (generator, golden, oracle, invariants, concurrency, chaos, load).

## Deliverables
- 40-cart golden pack (8 greedy traps); official pack runner if supplied, reported separately.
- Invariant checker over all stored quotes, orders, claims and refunds.
- Chaos: kill replica mid-quote and mid-prepare, restart gateway around activation, drop NOTIFY, restart Postgres mid-transaction, lose write responses.
- k6 constant-arrival load with publish mid-load.

## Correctness acceptance
- Golden 40/40; invariants hold after every chaos scenario; replay 200/200; race exactly 1.

## Latency / execution acceptance
- k6 at 200 req/s, 500 rules, 30-line carts: achieved throughput, dropped iterations, errors by cause, end-to-end p50/p95/p99.
- Representative and dense-overlap workloads reported separately.
- If p95 ≥ 50 ms: marked **unmet**, CPU and block profiles captured, bottleneck and fix documented.

## Prompt
Do Phase 8 from docs/phases/phase-8.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
