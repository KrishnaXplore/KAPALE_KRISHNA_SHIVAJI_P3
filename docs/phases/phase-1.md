# Phase 1 — Dynamic rule language

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☐ |
| Result / commit | — |

## Goal and scope

Build the typed, composable rule language in Go under `internal/rules`. The pipeline reads JSON, validates it, classifies conditions by evaluation stage, compiles evaluation plans, and indexes candidate rules. Successful compilation returns a complete, immutable rule set ready for publication.

Use the Phase 0 schema and semantics as the contract (`docs/ALGORITHM.md` §1–4, `docs/schema/`). Split `internal/rules` into smaller packages when the implementation has distinct responsibilities that warrant them.

**Replaces the 1a prototype.** The six-type `internal/rules` API is replaced by the schema v1 model. Keep its strict decoding, error collection, half-open windows, tie order (priority ↓, id ↑) and bitset index ideas; replace its raw-bytes checksum with the canonical checksum.

## Deliverables

### 1. Strict decoding and validation

- Reject **duplicate keys** (Go's `encoding/json` silently keeps the last one, so decode with a token-level reader), unknown fields, trailing JSON, unsupported schema versions, and out-of-range values.
- Keep numbers exact. Decode money as integer minor units and discounts as integer basis points, following Phase 0's number formats: integer literals only (`4000.0` and exponents rejected), RFC 3339 UTC times with `Z`, `HH:MM` for `time_of_day`.
- Enforce payload size (≤ 1 MiB) **before** decoding. Enforce the documented limits for expression depth (6) and node count (32), selector leaves (16), rule count (2,000), slots (4), slot quantity (20) and repeats (50) **before** expensive compilation.
- For malformed JSON, report the parse location (byte offset, line and column). For well-formed JSON, collect independent validation errors in stable order (document order, then field order) up to a cap of **100**, followed by a final `N more errors not shown` entry. Each error has the field path, what failed, and the allowed value or format. Example path: `rules[3].pattern[1].select.all[0]`.
- Run every case in `docs/schema/invalid/` as a Go test with its expected path and reason. Retire the Python `docs/schema/check.py` once the Go tests cover the same cases, so CI needs no Python.

### 2. Typed conditions and stage classification

- Support `all`, `any`, and `not` over typed predicates, and typed selectors for SKU, category, brand, tags, attributes and price ranges.
- Define the minimal **item attribute model** the selectors read (SKU, category, brand, tags, attributes, unit price). Catalog versioning and publishing belong to Phase 4.
- Enforce the v1 stages from Phase 0. Context predicates belong in `eligibility`, item and quantity matching in `pattern`, and conditions on the subtotal after item discounts in `requires`.
- Reject cross-stage references with field-level errors. Preserve pattern slot roles, quantities and pick strategy for the pricing engine. Validate references: benefit slot exists and is a `target`, order benefits have no target slots, slot names are unique.
- Compile conditions into flat evaluation plans and selectors into prepared matchers. Evaluation order is deterministic and independent of Go map iteration.
- The evaluation context carries the **business timezone** for `day_of_week` and `time_of_day`, together with evaluation time, branch, channel and customer facts.
- Stage-1 evaluation returns a **rejection reason**, not only true or false: `revoked`, `disabled`, `outside_window`, `branch_or_channel`, `facts_unavailable`, `limit_used`, `eligibility_false`, chosen by the fixed precedence in ALGORITHM §5. Revocation and customer-limit inputs are supplied by the caller.

### 3. Candidate index

- Build inverted indexes from selector keys to rule bitsets. Combine matching bitsets with the cart-wide list and the fallback list, and return candidates in stable rule order.
- Put rules without a safe index key in the fallback list. For example, `sku == "shirt" OR price < 1000` needs a safe lookup path for both alternatives. If the price branch has no safe index key, include the rule through the fallback list.
- Enforce the **fallback-list cap of 100 rules per version** at compile time, with a field-level error naming the rules that caused it.
- Document why each index key is safe (ALGORITHM §4 key rules). The index may retain extra candidates for later checks. It must retain every rule that could legally apply.

### 4. Canonical checksum and immutable snapshot

- Apply the documented defaults and serialize using Phase 0's canonical JSON rules (RFC 8785). Sort only order-insensitive arrays (`in` lists, `all`/`any` children, rules by `id`) and preserve array order where it affects semantics. Compute SHA-256 over the canonical payload.
- Keep the schema version with the compiled snapshot. Equivalent inputs under the canonicalization contract produce the same checksum.
- Own the compiled data. Changes to caller-owned inputs or returned candidate lists cannot change the snapshot. Concurrent lookups may share the snapshot and use request-local scratch space.
- Return a compiled snapshot only after validation and compilation succeed. The publish phase owns activation and checks against rule history, such as preventing reuse of retired IDs and changes to an existing `limit_key`. The Phase 0 fixture `compiler-limit-key-changed.json` therefore moves to Phase 4.

## Correctness acceptance

- [ ] All six Aptos rule types, the rolling 30-day modifier, and the tiered, spend-X-get-gift, and weekday examples (`docs/schema/examples/`) compile. Fixtures assert the expected stages, selectors, and candidates.
- [ ] At least 50 invalid-rule cases check the expected error path and reason, including every case in `docs/schema/invalid/` except the history-dependent one. Include duplicate and unknown fields, trailing JSON, numeric bounds, invalid references, complexity limits, the fallback cap, and multiple independent errors in one document (including the error cap).
- [ ] Indexed lookup retains every candidate found by an independent full scan. Cover `OR`, negation, ranges, multi-slot patterns, cart-wide rules, and rules without safe index keys.
- [ ] Stage-1 evaluation returns the expected reason for each rejection, and the highest-precedence reason when several apply. Cover timezone boundaries for `day_of_week` and `time_of_day`.
- [ ] Canonicalization tests cover equivalent object key order, defaulted fields, and arrays whose order affects semantics.
- [ ] Parser fuzzing checks for panics and verifies that accepted inputs satisfy the schema invariants and compile reproducibly after a canonical round trip.
- [ ] Tests verify snapshot immutability and concurrent reads. `go test -race ./internal/rules/...` passes.

## Latency and execution acceptance

- [ ] Prepare a 500-rule version at **p95 below 50 ms** on the reference machine. Include parsing, validation, canonicalization, checksum, compilation, and index construction.
- [ ] For a representative 30-line cart with 500 compiled rules, candidate lookup is **p99 below 0.5 ms** with **at most two allocations per lookup**. Report fallback-heavy results separately.
- [ ] Stage-1 eligibility evaluation makes **zero allocations per rule** when given a prepared context.
- [ ] Record fixture composition, hardware, Go version, concurrency, and scratch-space reuse. Report `ns/op`, `B/op`, and `allocs/op` from Go benchmarks. Report p95 and p99 from per-operation latency samples.

## Phase boundary

Phase 1 proves that rule definitions compile and that candidate lookup preserves every potentially eligible rule. Phase 2 verifies the final prices and winning combinations. The publication phase verifies history checks and that a failed compile leaves the active version serving.

## Prompt

Complete Phase 1 from `docs/phases/phase-1.md` using the Phase 0 contracts. Run the correctness tests, race tests, fuzzing, and benchmarks. Record the results and commit hash here and in `docs/PHASES.md`.

## Result

Record changed files, test and fuzz results, benchmark results with workload details, any unmet targets, and the commit hash.
