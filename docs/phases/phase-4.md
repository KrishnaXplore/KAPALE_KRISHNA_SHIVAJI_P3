# Phase 4: Persistence and versioning

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Durable state in PostgreSQL 16 via `pgx`, no ORM. Package: `internal/postgres` (+ `migrations/`).

## Deliverables
- Migrations: rule_versions (immutable, checksum), active_version, quotes (write-once, full inputs + result + trace hash), orders, redemptions, customer_visits, refunds, refund_units, operations (idempotency), audit log.
- Publish protocol: persist prepared version → every replica compiles same checksum → commit active pointer → gateway swaps admission pointer. Failed prepare keeps the old version.
- Replay from saved inputs with the saved semantics version and work budget.

## Correctness acceptance
- History checks at publish: retired IDs cannot be reused and an existing `limit_key` cannot change, including the Phase 0 fixture `docs/schema/invalid/compiler-limit-key-changed.json` (moved here from Phase 1).
- Catalog versions (trusted prices, ADR 0006) published like rule sets; quotes pin `catalog_version`.
- `promotion_ids` registry (no ID reuse, immutable `limit_key`) and `revocations` table.
- Every constraint in docs/database.md §1 tested by writing violating rows directly (bypassing app code).
- Mid-load publish: no quote mixes versions.
- 200/200 old quotes replay to identical totals and trace hashes, including quotes past checkout expiry.
- Old versions cannot be modified (DB constraint + test).

## Latency / execution acceptance
- Quote insert p95 < 8 ms at 200 req/s; connection-pool wait measured.
- Old compiled versions loaded on demand and cached with a bound; replay < 2 s.
- Rule cache refresh never blocks in-flight pricing (atomic pointer swap).

## Prompt
Do Phase 4 from docs/phases/phase-4.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
