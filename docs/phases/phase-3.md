# Phase 3 — Monetary correctness and deterministic traces

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ |
| Result / commit | allocation, refunds, money checks, canonical trace; settle p99 0.05–0.10 ms · commit: owner |

## Goal and scope

Turn Phase 2's proven winner into exact per-rule and per-unit allocations, refundable paid amounts, and a deterministic explanation. Keep this work in `internal/pricing`. Pass rule, catalog, pricing semantics, and search versions as inputs.

Phase 4 persists the allocation records. Phase 5 enforces at-most-once refunds across requests. Phase 7 checks trace equality across replicas. Phase 8 runs the money invariants against stored data.

## Starting point

Reuse Phase 2's checked `mulDiv`, round-down `percentOf`, largest-remainder `allocate`, bundle allocation, per-unit item savings, and rejection evidence.

## Deliverables

### 1. Settle the proven winner

- Use the same integer arithmetic, rounding, and discount order as the solver. Assign item savings to their target units and spread bundle savings over the application's components under `docs/ALGORITHM.md` §5.
- Allocate each order rule's actual saving across the **lines' remaining balances** (ALGORITHM §5; a line whose balance is 0 receives nothing) by largest remainder. Break equal remainders in favor of the last line in original cart order. Split each line's share across its units by their remaining balances, with ties going to the last unit.
- Reduce balances after each allocation. Each rule's allocations must sum to its actual saving, and no allocation may exceed the amount still payable.
- Record per-unit discounts in the API's `{rule, amount}` shape and evaluation order. Compute each unit's `paid = unit price − Σ its discounts`.
- **Compare the settled payable total with the winning total returned by Phase 2.** If they differ, return an invariant error. Derive unit and line totals from the same allocation records.

### 2. Check money and calculate refunds

- Implement `CheckMoney` for M1–M4 and `CheckRefunds` for M5. M6 (no floating point in pricing code) is covered by `TestNoFloats`, which parses the package source; record it in `docs/traceability.md`.
- Calculate a refund by summing the stored `paid` amounts of the requested unit IDs. Reject unknown units and duplicate IDs within a request. Preserve these records for Phase 4 persistence and Phase 5 refund accounting.
- Keep the bounds aligned across the rule schema, `validateCart`, and Phase 4 catalog validation. Rule money and unit prices are capped at **10¹⁰ minor units**, percentages at **10,000 basis points**, and carts at **500 units**. The maximum gross cart is **5 × 10¹² minor units**.
- Use checked arithmetic and 128-bit intermediates for wide products. Reject out-of-range inputs at the validation boundary. Test any private helper panic on an invalid precondition separately.

### 3. Encode the canonical trace

- Use fixed-order integer JSON with explicitly ordered lists. Include the rule, catalog, pricing semantics, and search versions, gross and payable totals, item and order savings, applied rules and units, per-unit allocations and `paid`, and rejected rules.
- Keep rule order, unit order, and rejection precedence consistent with `docs/ALGORITHM.md`. Use `tie_break` and `worse_total` when supported by Phase 2's search evidence. Use the documented general reason otherwise.
- Hash the canonical bytes with SHA-256 and return `sha256:<hex>`. Keep quote IDs, request IDs, replica IDs, timings, and search statistics outside the hash.
- Pin the encoding through the pricing semantics version: the encoder is selected by the recorded semantics version, and an unknown version is an error, not a hash. An incompatible encoding change requires a new semantics version, and replay keeps the encoder of every recorded version. (Cost accepted: any trace format change is a semantics version change.)
- Build and serialize the full trace once for the winning result.

## Correctness acceptance

- [x] The settled total equals the exact Phase 2 winner total. Rule savings, line discounts, unit discounts, and final `paid` amounts reconcile.
- [x] A $10 discount across three $10 lines allocates **333 / 333 / 334 cents**. Returning the last line refunds **666 cents**. The greedy-trap cart still prices at **$34**.
- [x] Tests cover ties within a line, two 1¢ lines with two 1¢ order discounts, order savings after item discounts, bundle caps, zero balances, and partial-quantity refunds.
- [x] `rapid` properties cover **M1–M5**; **M6** by `TestNoFloats`. Report the number of cases that reached settlement and the number that exhausted the search budget. Exercise money properties on bounded, solvable fixtures and test budget exhaustion separately.
- [x] Run `CheckMoney` on every successful result in the oracle and golden tests. Test duplicate and unknown refund IDs and verify that refunded plus retained paid amounts equal the original total.
- [x] Boundary tests cover 500 units priced at 10¹⁰, rule amounts at the cap, and 10,000 basis points. Supported inputs settle without overflow. Oversized inputs return validation errors.
- [x] **1,000 repeated runs** with pinned inputs produce identical canonical trace bytes and hashes. Check `GOMAXPROCS=1` and the default, and verify the golden hashes in a separate process.

## Latency and execution acceptance

- [x] Allocation, trace construction, serialization, and hashing reach **p99 below 1 ms** for a representative 30-line winner. Measure this separately from search using per-operation latency samples.
- [x] Report a high-unit, high-rejection fixture separately. Record unit count, emitted unit-rule discount records, and trace entries. Account for allocation scans and sorting when explaining how cost grows.
- [x] Record p50/p95/p99, `ns/op`, `B/op`, `allocs/op`, sample count, and workload. The search performs the arithmetic needed to compare prices. Full allocation records and serialized traces are built for the winner.
- [x] Compare `BenchmarkPrice` against the Phase 2 run (`docs/results/phase-2/bench.txt`; the stored baseline is still Phase 1's) using the same fixtures, search settings, and hardware. Apply the documented **20% regression threshold** and report proof rate alongside latency.

## Prompt

Implement Phase 3 from this file. Apply the scoped pricing changes, run the worked examples, oracle and golden tests, property tests, determinism checks, and benchmarks. Run `scripts/verify.sh phase-3` and record the checks performed, including any incomplete checks. Update `docs/PHASES.md`. The project owner commits and records the hash.

## Result

Verified with `scripts/verify.sh phase-3` (Apple M4, Go 1.27.4; raw results in `docs/results/phase-3/`): gofmt, vet, schema check, `go test -race` on every package (55 top-level tests; oracle sweep 678 s), FuzzCompile 60 s, benchmarks with no regression over 20 % against the stored (Phase 1) baseline. Phase 2 comparison in `docs/results/phase-3/compare-phase-2.txt`.

**Changed files.** `internal/pricing`: `allocation.go` (order allocation, `addDiscount`, `CheckMoney`, `Refund`, `CheckRefunds`, `LineTotals`, `ErrMoney`), `trace.go` (canonical trace, `TraceHash`, `SemanticsV1`, `ErrSemanticsVersion`), `types.go` (`Unit.OrderDiscount`, `Paid`, `Discounts`; `UnitDiscount`), `price.go` (per-rule unit records from the discount log, order allocation, settlement mismatch → `ErrMoney`), `bestfirst.go` (propagates the settlement error); tests `allocation_test.go`, `allocation_bench_test.go`, `golden_test.go`; `testdata/trace-hashes.json` and six golden carts (`order-largest-remainder-lines`, `-units`, `order-one-cent-lines`, `order-after-item-discount`, `order-zero-balance-line`, `bundle-capped-by-balance`). `harness/oracle/oracle_test.go` runs `CheckMoney` on every result. Docs: this file, `docs/ALGORITHM.md` §5 (trace contents), `docs/traceability.md` (M6 test).

**Correctness.**
- Worked examples: 333 / 333 / 334 and refund 666 (golden); greedy trap still $34 (golden, oracle-checked).
- Settlement: the settled total equals the search's winning total on every result (else `ErrMoney`); `CheckMoney` (M1–M4) passes on every golden cart under v1–v3 and on every oracle-comparison cart (18,000 seeded carts).
- `rapid` (10,000 cases each): `TestMoneyProperties` (random item and order rules, prices 0 … 10¹⁰): 9,980 reached settlement, 20 exhausted the search budget (skipped: no winner to allocate). `TestMoneyPropertiesSmall` (every rule type, v1–v3): 29,988 settled, 12 budget-exhausted. Each settled case checks M1–M5: random two-part refunds conserve money, duplicates and unknown units are rejected. M6: `TestNoFloats`. Budget exhaustion itself is `TestBudgetGuards`.
- `CheckMoney` detects each of six injected corruptions (`TestCheckMoneyDetects`).
- Limits: 500 units at 10¹⁰ with a bundle, 99.99 % and 10¹⁰-amount order rules settle with gross 5 × 10¹²; prices above 10¹⁰ or negative, 594 units, amounts above 10¹⁰ and 10,001 bp are rejected by validation; `mulDiv` panics past int64 (tested separately).
- Determinism: 1,000 runs × v1–v3 × `GOMAXPROCS` 1 and 10 give identical trace bytes and hashes, equal to `testdata/trace-hashes.json` from earlier processes.

**Trace.** Version 1 encoding: fixed-order integer JSON (versions, gross, item and order savings, total, applied rules with slots as `line#pos`, units with price, paid and `[rule, amount]` discounts, rejected `[rule, reason]`), SHA-256 as `sha256:<hex>`; selected by semantics version, unknown version → `ErrSemanticsVersion`; Stats, IDs and timings excluded.

**Latency** (`BenchmarkSettle`: allocation + trace + serialization + hash, search excluded; 6 runs; per-cart samples):

| Fixture | Samples | Units | Discount records | Trace entries | p50 | p95 | p99 | ns/op | B/op | allocs/op |
|---|---|---|---|---|---|---|---|---|---|---|
| representative (30 lines, 500 rules) | 198 | 59.7 | 102.4 | 134.7 | 18–19 µs | 28–35 µs | 48–100 µs | 21–22 µs | 52 KB | 395 |
| high-units (100 lines ≤ 5 qty, 2,000 rules) | 100 | 298.9 | 511.6 | 600.8 | 72–83 µs | 86–179 µs | 168–399 µs | 80–96 µs | 196 KB | 1,354 |

Target p99 < 1 ms met on both. Cost grows with units and records: one pass per applied item rule over its units, and per order rule an `allocate` over the lines plus one per line over its units, each sorting its remainders (O(L log L + Σ qᵢ log qᵢ) per order rule); trace size is linear in units + applied + rejected. Adversarial has no proven cart within the budget, so no settle sample.

**`BenchmarkPrice` against Phase 2** (`docs/results/phase-2/bench.txt`, same machine, fixtures and settings): proof rate unchanged (representative v3 198/200, adversarial 0/200). Representative v3: 383 → 394 µs/op (+2.8 %), all-attempt p95 1.92 → 1.96 ms (+1.8 %), p99 6.31 → 6.37 ms (not significant), B/op +6.4 %, allocs/op +10.0 % (the unit allocation records); adversarial unchanged. All within 20 %.

**Unmet / deferred.** None of this phase's targets unmet. Cross-replica trace equality (Phase 7), stored-data invariant checker (Phase 8), persistence of allocations (Phase 4) and at-most-once refunds across requests (Phase 5) are by design later.
