# Phase 0 — System design and contracts

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ (first draft `4fe4cf2`; open items below) |
| Result / commit | — |

## Goal

Agree on the contracts, correctness guarantees and latency budget before writing the Go backend. One modular codebase, a thin version-stamping gateway, two pricing replicas, PostgreSQL 16; Docker Compose starts the stack. Phase 0 produces design and schema-validation evidence only. Solver, concurrency and load results belong to the implementation phases.

## Deliverables

### 1. Architecture and ownership — `DESIGN.md` (≤ 2 pages)

- Component diagram: how the gateway admits requests, how replicas price carts from compiled rules, catalog and customer facts in memory, and what PostgreSQL owns.
- Control plane (drafts, validate, simulate, publish, revoke) separated from the data plane (quote, replay, redeem, refund); simulation and replay on bounded pools that cannot raise quote latency.
- Trusted inputs: SKU and quantity from service callers; **prices from a pinned catalog version** (ADR 0006); **customer ID from a verified token**.
- Version routing, component recovery, and what limits availability and throughput (single gateway and primary: ADR 0005).
- Failure table.
- **Per-stage latency budget** that sums to the 50 ms p95 target.

### 2. Rule schema and evaluation stages — `docs/schema/`, `docs/ALGORITHM.md` §1–3

- Versioned JSON with `eligibility`, `pattern`, `benefit`, `requires`, `policy`, `availability`. JSON Schema plus examples for **all six Aptos rule types** and the rolling 30-day limit, plus rules beyond the templates (tiers, spend-X-get-Y, combos).
- **Invalid example files**, each rejected, run by a repeatable check script.
- Stable rule IDs and the ID lifecycle (no reuse; immutable `limit_key`), defaults for every optional field, **exact number formats** (integers for money and basis points; RFC 3339 UTC times), **canonical JSON for the checksum** (key order, whitespace, number form), and the **schema compatibility policy** (how v2 is introduced and how v1 versions keep replaying).
- Stages: context predicates in `eligibility` (stage 1), item and quantity matching in `pattern` (stage 2), conditions on the subtotal after item discounts in `requires` (stage 3). Boolean `all`/`any`/`not` only within a stage. A reference to another stage is rejected with a **field-level error**.
- Candidate indexing: inverted index by selector keys; **rules with no safe index key** (`not` selectors, price-only selectors, empty patterns) go in an always-evaluated list that counts against complexity limits, so no rule is silently skipped.
- **One central compatibility table** (which applications may share units and carts) and the **`pick` pool rule** for cheapest/most expensive, with edge cases.
- Domain definitions: unit, visit (one committed order, ADR 0007), customer limit, half-open window.

### 3. Pricing, money and trace — `docs/ALGORITHM.md` §4–5

- Legal combinations defined; item conflicts modelled as **weighted set packing with conflicts**.
- **Written derivations** a reviewer can follow step by step: the **$34** greedy trap (and why greedy gives $40), the **333/333/334** split and the **$6.66** partial refund.
- Whole-cart branch-and-bound with a valid greedy incumbent and an **independent brute-force oracle** for small carts. How the full search handles **subtotal-dependent order benefits** (stage 3 and thresholds checked on complete candidates; joint search when they couple components).
- Bound: savings from all remaining compatible possibilities, including **stacked order discounts**; prune only when a branch cannot match or improve the incumbent (strictly worse).
- Tie-break: total → rule priority and ID (first differing rule in tie order; ADR 0008) → stable unit assignment.
- Speed-ups (dominance, decomposition, memoization) are **off by default behind flags**; each is enabled only after oracle tests show identical results, with its precondition documented.
- Worst-case size argument and why the guards hold for the intended workload.
- Checked integer minor-unit arithmetic (128-bit intermediates); largest remainder against remaining line balances, ties to the last eligible line; per-unit `paid` stored for refunds; money invariants M1–M6.
- Deterministic trace: versions, applied rules, affected units, savings, one rejection reason per rule by fixed precedence; quote ID, timing and replica outside the hash.

### 4. Publishing, replay, checkout and refunds — `docs/database.md`, `docs/api.md`

- Publish lifecycle `draft → prepared → active`: replicas compile and verify the checksum before activation; **gateway pointer swap is the linearization point**; a restart resolves an uncertain activation from the durable pointer before admitting; publish is idempotent.
- Retries and rerouting **keep the stamped version and evaluation time**.
- Replay uses the saved priced cart, evaluation time, customer facts, rule version, catalog version, work budget and **pricing semantics version**; evaluators for retained semantics versions stay available.
- Checkout: lock order operation → customer → quote; expiry and repricing at **`clock_timestamp()` after the locks**; order, claim and visit commit together; **one order per quote** (`UNIQUE quote_id`); a lost claim or revoked rule returns a revised quote with the reason; an abandoned quote consumes nothing.
- Refunds use stored `paid` amounts; unique unit records prevent double refunds; refund ownership by role.
- Idempotency (principal, scope, key, fingerprint) and error contracts for every state-changing operation, including what a retry returns after a crash.
- Full table of database constraints; customer-cache protocol (revisions, LISTEN before load, reconciliation, `facts_unavailable`).
- `docs/security.md`: trust boundaries, roles and publish permissions, revocation, audit records, resource limits. Quote retention and backup in `docs/database.md`.
- **Draft simulation documented as the Level 3 feature.**

### 5. Limits and verification — `docs/ALGORITHM.md` §4, §6, `docs/traceability.md`

- Publish-time limits (nesting, condition nodes, slots, slot qty, repeats, rule-set size and bytes) and cart limits (lines, qty per line, units), and how they relate to the intended workload.
- Search guards: **35 ms and 200,000 work units**, counting candidate generation as well as search and evaluation; reaching a guard before optimality is proven returns `503 search_budget_exceeded`. Guards are **separate** from the end-to-end target.
- End-to-end target: **quote p95 < 50 ms at 200 req/s, 500 active rules, 30-line carts, including quote persistence**; report successful throughput, errors by cause and dropped requests; representative, dense-overlap and adversarial workloads defined; if missed, record the profile and the fix.
- `docs/traceability.md` maps every Aptos requirement and review gap to its mechanism, planned test and phase: golden carts, 1,000 deterministic traces, exact-sum allocation, atomic publish under load, 200 historical replays, the 200-attempt race across both replicas.
- ADRs in `docs/decisions/` for every non-obvious choice.

## Done when

- [ ] Schema examples for all six Aptos rule types (and the beyond-template rules) validate; every invalid example is rejected, by a script anyone can re-run.
- [ ] A reviewer can derive the **$34** best price, the **333/333/334** allocation and the **$6.66** partial refund from the written rules alone.
- [ ] Canonical checksum, number formats, defaults, schema compatibility and the no-index-key rule list are specified.
- [ ] Publish, replay, checkout and refund contracts state what happens on retries and crashes, including uncertain activation and the semantics version used by replay.
- [ ] Every required invariant and every review gap has a test and a phase in `docs/traceability.md`; search guards are clearly separate from the end-to-end target; the per-stage budget sums to 50 ms.
- [ ] Speed-up flags and the oracle evidence needed to enable each are documented.
- [ ] Design and supporting documents agree; `DESIGN.md` is ≤ 2 pages; internal links resolve; the design commit is recorded below.

## Status of the first draft (`4fe4cf2`)

| Area | State |
|---|---|
| Architecture, failure table, latency budget, 2 pages | done |
| Schema, six templates + beyond-template examples validate | done |
| Compatibility table, `pick` pool rule, visit definition | done |
| 12 review gaps (duplicate quote, trusted prices, identity, `clock_timestamp`, roles, revocation, ID lifecycle, constraints, cache, visit, money invariants, ops) | done |
| ADRs 0001–0008, traceability, worst-case argument | done |
| Invalid example files + re-runnable check script | **open** |
| Written derivations of $34, 333/333/334, $6.66 | **open** |
| Canonical checksum, number formats, defaults, schema compatibility | **open** |
| Rules with no safe index key | **open** |
| Pricing semantics version in quotes and replay | **open** |
| Speed-ups off by default behind flags, enabled on oracle evidence | **open** (draft enables them on preconditions) |
| Explicit subtotal-dependent order handling, retry/stamp contract, simulation as Level 3 | **open** (partly covered) |

## Prompt

Review and complete Phase 0 from `docs/phases/phase-0.md`. Close every open item, update the design and supporting contracts, validate the schema examples (valid and invalid), and record the checks and commit hash.

## Result

Record the changed files, checks performed, decisions still open, and commit hash.
