# Phase 3 — Monetary correctness and deterministic traces

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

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

- [ ] The settled total equals the exact Phase 2 winner total. Rule savings, line discounts, unit discounts, and final `paid` amounts reconcile.
- [ ] A $10 discount across three $10 lines allocates **333 / 333 / 334 cents**. Returning the last line refunds **666 cents**. The greedy-trap cart still prices at **$34**.
- [ ] Tests cover ties within a line, two 1¢ lines with two 1¢ order discounts, order savings after item discounts, bundle caps, zero balances, and partial-quantity refunds.
- [ ] `rapid` properties cover **M1–M5**; **M6** by `TestNoFloats`. Report the number of cases that reached settlement and the number that exhausted the search budget. Exercise money properties on bounded, solvable fixtures and test budget exhaustion separately.
- [ ] Run `CheckMoney` on every successful result in the oracle and golden tests. Test duplicate and unknown refund IDs and verify that refunded plus retained paid amounts equal the original total.
- [ ] Boundary tests cover 500 units priced at 10¹⁰, rule amounts at the cap, and 10,000 basis points. Supported inputs settle without overflow. Oversized inputs return validation errors.
- [ ] **1,000 repeated runs** with pinned inputs produce identical canonical trace bytes and hashes. Check `GOMAXPROCS=1` and the default, and verify the golden hashes in a separate process.

## Latency and execution acceptance

- [ ] Allocation, trace construction, serialization, and hashing reach **p99 below 1 ms** for a representative 30-line winner. Measure this separately from search using per-operation latency samples.
- [ ] Report a high-unit, high-rejection fixture separately. Record unit count, emitted unit-rule discount records, and trace entries. Account for allocation scans and sorting when explaining how cost grows.
- [ ] Record p50/p95/p99, `ns/op`, `B/op`, `allocs/op`, sample count, and workload. The search performs the arithmetic needed to compare prices. Full allocation records and serialized traces are built for the winner.
- [ ] Compare `BenchmarkPrice` against the Phase 2 run (`docs/results/phase-2/bench.txt`; the stored baseline is still Phase 1's) using the same fixtures, search settings, and hardware. Apply the documented **20% regression threshold** and report proof rate alongside latency.

## Prompt

Implement Phase 3 from this file. Apply the scoped pricing changes, run the worked examples, oracle and golden tests, property tests, determinism checks, and benchmarks. Run `scripts/verify.sh phase-3` and record the checks performed, including any incomplete checks. Update `docs/PHASES.md`. The project owner commits and records the hash.

## Result

Record changed files, oracle and property-test results, settled and budget-exhausted case counts, trace encoding and determinism evidence, benchmark measurements, unmet targets, and the commit hash.
