# Phase 0 — System design and contracts

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ Complete |
| Previous design baseline | `4fe4cf2` |
| Result / commit | design complete, all checks pass · `626c4a8` |

## Goal and scope

Finalize the production design before implementing the Go backend. Use one modular backend, a thin version-stamping gateway, two pricing replicas, and PostgreSQL 16. Run the stack with Docker Compose. Phase 0 produces design and schema-validation evidence only; solver, concurrency, recovery and latency evidence belong to the implementation phases.

## Deliverables

| Deliverable | Where | What to specify |
|---|---|---|
| Architecture and consistency | `DESIGN.md` | Component diagram, control plane vs data plane, data ownership, trusted inputs, consistency guarantees, failure and recovery behavior, per-stage latency budget, and trade-offs. Keep it within the brief's **two-page** limit and link to the detailed contracts. |
| Rule schema | `docs/schema/`, `docs/ALGORITHM.md` | Versioned JSON with typed `all`/`any`/`not` predicates, pattern slots (selector, quantity, role, pick strategy), benefits, post-item requirements (`requires`), policies, and availability. All six Aptos rule types, the 30-day modifier, and examples for tiers, spend-X-get-gift and weekday combos. Define defaults, **exact number formats** (integer minor units and basis points; RFC 3339 UTC), schema compatibility (how v2 arrives while v1 versions keep replaying), canonicalization and checksum. Valid **and invalid** example files with a re-runnable check script. |
| Evaluation stages and pricing invariants | `docs/ALGORITHM.md` | Context predicates (stage 1), cart patterns (stage 2) and post-item conditions (stage 3) stay in their declared stages for v1; cross-stage references fail publish with a field-level error. Unit consumption, cheapest-free selection (`pick` pool rule), stacking, repeats, exclusivity, `standalone`, and deterministic tie-breaks, all decided by **one central compatibility table**. Indexed lookup retains every potentially eligible rule; rules with no safe index key go in an always-evaluated **fallback list** counted against complexity limits. Domain definitions: unit, **visit = one committed order** (ADR 0007), customer limit, half-open window. |
| Optimization and exact money | `docs/ALGORITHM.md` | Item conflicts as weighted set packing with conflicts; how order benefits and thresholds depend on the selected item discounts. Exact whole-cart branch-and-bound, greedy incumbent, independent exhaustive oracle. Bounds (including stacked order discounts; prune only when strictly worse), dominance, decomposition and memoization, each with the conditions that preserve **both the winning total and the tie-break**; each is **off by default behind a flag** until oracle tests show identical results. Checked integer arithmetic (128-bit intermediates), largest remainder against remaining line balances (ties to the last eligible line), stored per-unit `paid` for refunds, money invariants **M1–M6**. Written derivations of $34, 333/333/334 and the 666-cent refund. Deterministic trace with fixed reason precedence. |
| Persistence and lifecycle | `docs/database.md` | Tables, **every constraint** (incl. `UNIQUE orders.quote_id`, unique refund unit, single active pointer, immutable versions), lock order and timeouts, idempotency, quote and rule retention, backup and restore, customer-fact cache (revisions, LISTEN before load, reconciliation, `facts_unavailable`). Prepare → activate protocol, gateway cutover as the linearization point, recovery after an ambiguous commit. Checkout locks operation → customer → quote, uses **`clock_timestamp()` after the locks**, and commits order, 30-day claim and visit increment together. An abandoned quote consumes nothing. Replay inputs include the **pricing semantics version**. |
| API contracts | `docs/api.md` | Requests, responses and errors for quote, replay, redeem and refund; draft creation, validation, **simulation (the Level 3 feature)**, publishing, revocation, version listing and retrieval. The revised-quote response when checkout eligibility changes, and what each retry returns after a crash. |
| Security and operations | `docs/security.md` | Trust boundaries; trusted prices from the pinned **catalog version** (ADR 0006); customer identity from a verified token; authentication, roles and refund ownership; **credential lifecycle** (issue, rotate, revoke service tokens and HMAC keys); **promotion revocation and rule-ID lifecycle** (no reuse, immutable `limit_key`); publish audit records; request and resource limits; graceful shutdown. |
| Test strategy and traceability | `docs/traceability.md` | Map each Aptos requirement and each review gap to the enforcing mechanism, the test and the phase that runs it: independent oracle, official golden carts (reported separately) and local fixtures, parser fuzzing, allocation properties, concurrent redemption, replica and database recovery, k6 load. |
| Architecture decisions | `docs/decisions/` | ADRs 0001–0008, each with **context, alternatives considered, decision, consequences**: typed rule language, claim at checkout, version-aware gateway and cutover, exact search with explicit failure, single tenant and availability limits, trusted catalog prices, visit definition, tie-break. |

## Must not regress

These were resolved in the `4fe4cf2` baseline and must stay explicit in the documents:

| # | Guarantee |
|---|---|
| 1 | One order per quote: quote row locked, `UNIQUE orders.quote_id`, whatever the idempotency key |
| 2 | Prices only from the pinned catalog version; client prices rejected; open prices signed |
| 3 | Customer ID only from a verified token |
| 4 | Expiry and checkout repricing at `clock_timestamp()` after the locks |
| 5 | Roles, refund ownership, publish permissions |
| 6 | Promotion revocation: pinned quotes repriced at checkout; replay unchanged |
| 7 | Rule IDs never reused; `limit_key` immutable |
| 8 | Full database constraint table |
| 9 | Revisioned customer cache with reconciliation; `facts_unavailable` ≠ zero visits |
| 10 | Visit = one committed order |
| 11 | Money invariants M1–M6 |
| 12 | Graceful shutdown, request limits, schema versioning, retention, backup |
| — | One central compatibility table; `pick` pool includes the rule's own qualifiers |
| — | Speed-ups off by default until oracle evidence |
| — | Per-stage budget sums to 50 ms |

## Correctness acceptance

- [x] Every Aptos requirement and review gap maps to a design decision and a planned test in `docs/traceability.md`.
- [x] The JSON Schema examples validate, and representative invalid rules fail with **actionable** errors (JSON path, what is wrong, what is allowed), by a script anyone can re-run.
- [x] A reviewer can derive the **$34 greedy-trap result**, the **333/333/334 cent split** and the **666-cent refund** from the written rules alone.
- [x] Canonical checksum, number formats, defaults, schema compatibility and the fallback list are specified.
- [x] Publishing has a single documented cutover point; in-flight quotes keep their version; retries and rerouting preserve the stamped inputs; an ambiguous activation is resolved from the durable pointer before admitting.
- [x] Replay keeps the priced cart, evaluation time, customer facts, rule version, catalog version, work budget and pricing semantics version needed to reproduce the total and trace.
- [x] The test plan covers 1,000 identical traces, publishing mid-load, 200 historical replays, and exactly one successful claim from 200 concurrent redemption attempts across two replicas.
- [x] Every item in **Must not regress** is still stated in the documents.
- [x] Design and supporting documents agree; `DESIGN.md` ≤ 2 pages; internal links resolve.

## Latency and execution acceptance

- [x] Numerical limits for rule-set size and bytes, expression depth and nodes, slots, slot quantity, repeats, cart lines and units, and how they affect search cost on representative and dense-overlap carts.
- [x] What counts toward the **35 ms and 200,000-work-unit search guards**, including candidate generation and evaluation; exhausting a guard before the optimum is proven returns `503 search_budget_exceeded`. Guards are separate from the end-to-end target.
- [x] Per-stage timing for gateway, decode, **queueing**, filtering, search, allocation and trace, persistence and encode, **summing to the 50 ms p95 target** with stated headroom. Scored target: **end-to-end p95 < 50 ms at 200 req/s, 500 active rules, 30-line carts**, including quote persistence.
- [x] Representative, dense-overlap and adversarial workloads defined; reports include successful throughput, errors by cause, dropped iterations and p50/p95/p99. If p95 misses, capture a profile and identify the fix.

## Items against the `4fe4cf2` baseline (all closed)

| Item | State |
|---|---|
| Architecture, failure table, latency budget, 2 pages | done |
| Schema; six templates + beyond-template examples validate | done |
| Compatibility table, `pick` pool rule, visit definition | done |
| 12 review gaps | done |
| ADRs 0001–0008, traceability, worst-case argument | done |
| Invalid example files + re-runnable check script with actionable errors | done |
| Written derivations of $34, 333/333/334, 666 | done |
| Canonical checksum, number formats, defaults, schema compatibility | done |
| Fallback list for rules with no safe index key | done |
| Pricing semantics version in quotes and replay | done |
| Speed-ups off by default behind flags; conditions preserving total and tie-break | done |
| Queueing stage in the latency budget | done |
| Alternatives section in every ADR | done |
| Credential lifecycle (issue, rotate, revoke) | done |
| Subtotal-dependent order handling, retry/stamp contract, simulation as Level 3 | done |
| Official golden pack and recovery tests in traceability | done |

## Prompt

Complete the Phase 0 design review from `docs/phases/phase-0.md`. Check the contracts against the Aptos brief, close every open item, keep every **Must not regress** guarantee, validate the schema examples (valid and invalid), resolve inconsistencies across the documents, and record the results and commit hash.

## Result

**Changed documents**

| File | Change |
|---|---|
| `docs/ALGORITHM.md` | number formats, defaults, canonical form + checksum (RFC 8785), schema compatibility, pricing semantics version; index keys and the fallback list; speed-ups behind flags with total- and tie-preserving preconditions and enablement evidence; subtotal-dependent order benefits with a worked counter-example; work-unit accounting; §7 derivations of $34, 333/333/334 and 666 |
| `docs/schema/check.py`, `docs/schema/invalid/` | re-runnable check: 2 valid example sets, 16 invalid schema cases with actionable errors (path, problem, allowed values), 11 compiler-level fixtures for phase 1 |
| `docs/database.md` | `quotes.request_id UNIQUE`, `semantics_version`, `work_budget`; `credentials` table; quote retry and stamp contract |
| `docs/api.md` | stamp/retry contract, optional idempotency on quotes, `semantics_version`, `replay_unsupported`, simulation as the Level 3 feature, credential endpoints |
| `docs/security.md` | §8 credential lifecycle (issue, rotate, revoke), graceful shutdown |
| `docs/decisions/0001–0008` | alternatives considered in every ADR; ADR 0004 speed-ups behind flags |
| `DESIGN.md`, `docs/PHASES.md` | queueing stage in the latency budget (sums to 50 ms); replay semantics version; simulation as Level 3 |
| `docs/traceability.md` | review additions, recovery and official/local golden pack tests |

**Checks performed**

- `python3 docs/schema/check.py` → `RESULT: OK` (examples pass; all 16 invalid schema cases rejected with field-level messages).
- `DESIGN.md` renders to **2 pages** (headless Chrome, A4).
- All internal links **and section anchors** across `DESIGN.md`, `docs/`, ADRs and phase files resolve.
- Per-stage latency budget sums to **50.0 ms**.
- Every **Must not regress** guarantee found in the documents (UNIQUE quote, `clock_timestamp`, catalog version, verified customer, revocations, `limit_key`, reconciliation, visit definition, M1–M6, `standalone`, Level 3 simulation, semantics version).

**Decisions still open** (none block phase 1)

- Catalog authoring: catalog versions use the rule publish protocol, but the catalog draft format is not yet specified (phase 4).
- High availability: second gateway with a Postgres lease and DB failover are designed as a path only (ADR 0005).
- MILP solver kept as a future alternative behind the optimizer interface (ADR 0004).
- `check.py` needs Python `jsonschema`; phase 1 moves the same cases into Go tests so CI needs no Python.
- The phase 1a prototype hashes raw bytes; phase 1 must switch to the canonical checksum.

Design evidence only: solver, concurrency, recovery and latency results are recorded in phases 1–8.
