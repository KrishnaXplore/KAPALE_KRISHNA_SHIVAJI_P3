# Phase 1 — Dynamic rule language

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ |
| Result / commit | all acceptance met · commit added by the project owner |

## Goal and scope

Build the typed, composable rule language in Go under `internal/rules`. Read JSON, validate it, classify conditions, compile evaluation plans, and index candidate rules. A successful compile returns a complete, immutable rule set ready for publication.

Use `docs/ALGORITHM.md` and `docs/schema/` as the Phase 0 contract. The six-type 1a prototype is replaced by the composable v1 model; carry forward its relevant tests and helpers (strict decoding, error collection, half-open windows, tie order, bitset index) and replace its raw-bytes checksum with the canonical checksum. Split `internal/rules` into smaller packages when the implementation has distinct responsibilities that warrant them.

## Deliverables

### 1. Strict decoding and bounded validation

- Reject duplicate keys, unknown fields, trailing JSON, invalid Unicode, unsupported schema versions, and values outside their field ranges. (Go's `encoding/json` keeps the last duplicate key and replaces invalid UTF-8 with U+FFFD, so both need explicit token-level checks.)
- Reject invalid Unicode first. Apply NFC normalization only to fields explicitly designated by the Phase 0 schema (v1 designates only `name`, which is display text and never matched), before semantic validation and canonicalization. Apply the same policy to values those fields match against. Preserve exact identifiers and JSON keys unless the schema explicitly specifies otherwise, and reject any collisions introduced by normalization. This prevents a rule from silently matching a different SKU, tag, or attribute because the compiler changed how it represents the value.
- Read numbers as exact tokens before conversion. Money uses integer minor units and percentages use integer basis points. Accept integer literals only. Limit JSON integers to `[-9007199254740991, 9007199254740991]` before canonicalization, with tighter limits for individual fields as defined by the schema. Use RFC 3339 UTC timestamps with `Z` and `HH:MM` for `time_of_day`.
- Enforce the **1 MiB** payload limit before decoding. Check expression depth (**6**), nodes per expression (**32**), and leaves per selector (**16**) while reading the document. Enforce the remaining Phase 0 limits before compilation: **2,000 rules**, **4 slots per rule**, **20 units per slot**, and **50 repeats**.
- For malformed JSON, report the parse location (byte offset, line, column). For well-formed JSON, return independent validation errors in stable document and field order, capped at **100**. Set `errors_truncated` when another error would exceed the cap. Include the field path (e.g. `rules[3].pattern[1].select.all[0]`), reason, and allowed value or format.
- Keep a runnable JSON Schema check for the schema fixtures (`docs/schema/check.py`, or an equivalent schema validator if it is replaced). Exercise strict decoding and semantic validation separately in Go: every `docs/schema/invalid/schema-*.json` case runs through the Go decoder, and every `docs/schema/invalid/compiler-*.json` case except the history-dependent one runs as a Go test with its expected path and reason. Run history-dependent fixtures such as `compiler-limit-key-changed.json` in the publish phase.

### 2. Typed conditions and evaluation stages

- Support `all`, `any`, and `not` within each permitted stage, with typed selectors over SKU, category, brand, tags, attributes, and unit price.
- Define the minimal **item attribute model** the selectors read (SKU, category, brand, tags, attributes, unit price). Catalog versioning and publishing belong to Phase 4.
- Enforce Phase 0's stages. Context predicates belong in `eligibility`, item and quantity matching in `pattern`, and post-item subtotal conditions in `requires`. Reject cross-stage references with field-level errors.
- Preserve slot roles, quantities, and pick strategy for the pricing engine. Validate unique slot names, valid benefit references to target slots, and the absence of target slots on order benefits.
- Compile conditions into flat evaluation plans and prepare selector matchers. Evaluate `all`/`any` children in **canonical order** (ALGORITHM §1), so the checksum fully determines behaviour. Keep evaluation order independent of Go map iteration.
- Take evaluation time, business timezone, branch, channel, customer facts, and revocation inputs from the caller. Resolve the timezone outside repeated rule evaluation.
- Return the Stage 1 rejection reason using the fixed precedence in `docs/ALGORITHM.md` §5. Apply `facts_unavailable` according to the Phase 0 contract. Missing customer facts must never be treated as zero visits or as proof that a claim is unused.

### 3. Safe candidate indexing

- Build inverted indexes from selector keys to rule bitsets. Combine matches with the cart-wide and fallback lists, deduplicate rules, and return candidates in stable rule order.
- Include a rule in the fallback list whenever a potentially matching alternative lacks a safe index key. For example, with `sku == "shirt" OR price < 1000`, a SKU index alone would miss the price alternative.
- Enforce the Phase 0 cap of **100 fallback rules per version**. Report the affected rules in the validation error.
- Document why each index key is safe (ALGORITHM §4 key rules). Indexed lookup may return extra candidates for later checks. It must retain every rule that could legally apply.

### 4. Canonical checksum and immutable snapshot

- Apply documented defaults, serialize the normalized payload using **RFC 8785**, and compute SHA-256 over the canonical bytes. Reject out-of-range integers before serialization.
- Sort only collections the schema declares order-independent (`in` lists, `all`/`any` children, rules by `id`). Preserve authored order when it affects evaluation, rejection reasons, or trace output (pattern slots, benefit tiers if added). Test that normalizing Boolean operands changes neither results nor rejection reasons.
- Retain the schema version with the compiled snapshot. Equivalent inputs under the canonicalization contract must yield the same bytes and checksum.
- Copy caller-owned inputs and keep internal indexes private. Returned candidate lists cannot alter the snapshot. Concurrent lookups share the compiled snapshot and use request-local scratch space.
- Return the snapshot only after all validation and compilation checks pass. The publish phase owns activation and cross-version checks such as retired rule IDs and immutable `limit_key` values.

## Correctness acceptance

- [x] The six Aptos rule types, rolling 30-day modifier, tiered offers, spend-X-get-gift, and weekday combos (`docs/schema/examples/`) compile. Fixtures verify stages, selectors, slot references, and expected candidates.
- [x] At least 50 invalid cases verify error paths and reasons, including all Phase 0 invalid fixtures except the history-dependent one. Cover syntax, duplicate fields, invalid Unicode, number bounds, cross-stage references, invalid slots, complexity limits, fallback limits, and error truncation.
- [x] An independent full scan confirms indexed lookup retains every potentially eligible rule. Include `OR`, negation, price ranges, multi-slot patterns, cart-wide rules, and fallback rules.
- [x] Stage 1 tests cover each rejection reason, competing reasons, unavailable customer facts, and business-timezone boundaries.
- [x] Canonicalization tests cover reordered object keys, defaults, NFC on designated fields only (identifiers and matched values stay byte-exact), Boolean operand order, and meaningful array order. Distinct allowed integers near the safe boundary remain distinct in canonical bytes. Integers beyond that boundary are rejected before hashing.
- [x] Fuzz tests check parser robustness, validation invariants, and reproducible compilation after a canonical round trip.
- [x] Tests verify snapshot immutability. `go test -race ./internal/rules/...` passes under concurrent lookups.

## Latency and execution acceptance

- [x] Full preparation of a representative **500-rule version reaches p95 below 50 ms**, including decoding, validation, canonicalization, hashing, compilation, and indexing.
- [x] Candidate lookup for a representative **30-line cart with 500 rules reaches p99 below 0.5 ms** with **at most two allocations per lookup**.
- [x] Stage 1 evaluation makes **zero allocations per rule** with a prepared context.
- [x] Benchmark the supported **2,000-rule limit**, including a fixture with **100 fallback rules** and a separate cart-wide-heavy fixture. Report candidate counts and lookup latency for each.
- [x] Record hardware, Go version, fixture composition, concurrency, sample count, and scratch-space reuse. Report `ns/op`, `B/op`, and `allocs/op` from Go benchmarks, and calculate p95 and p99 from per-operation samples.

## Phase boundary

Phase 1 verifies rule preparation and candidate lookup. Phase 2 verifies final prices and winning combinations. The publish phase verifies history checks, activation, and continued service on the active version after a failed compile.

## Prompt

Implement Phase 1 using this file and the Phase 0 contracts. Run the schema checks, correctness tests, race tests, fuzzing, and benchmarks. Record the results here and in `docs/PHASES.md`; the project owner commits and adds the commit hash.

## Result

Implemented in `internal/rules` (decoder, canonical form, plans, index, stage 1). The 1a prototype moved to `internal/legacy/rules6` until Phase 2 replaces `internal/pricing`, its only user. Commit: *added by the project owner*.

**Files.** `json.go` strict reader (duplicate keys, invalid UTF-8, unpaired surrogates, nesting bound, exact number literals, byte offsets) · `errors.go` JSON Pointer field errors, cap 100, `errors_truncated` · `decode.go` typed decoding, defaults, limits, stage checks, cross-references · `canon.go` RFC 8785 writer and canonical child order · `plan.go` flat plans, `EvalContext`, stage-1 reasons · `index.go` key rules with the safety argument, bitset postings, scratch · `compile.go` `Compile` and `Snapshot` · `model.go` rule and item model. Tests: `fixtures_test.go`, `invalid_test.go`, `eval_test.go`, `canon_test.go`, `index_test.go`, `fuzz_test.go`, `bench_test.go`, `testdata/spend-x-get-gift.json`. Docs: ALGORITHM §1 (compiler rules beyond the schema, NFC policy, canonical evaluation order), §4 (`tags.all` key). Dependencies: `golang.org/x/text v0.25.0` (NFC; newest release that keeps Go 1.23), `pgregory.net/rapid v1.3.0` (tests).

**Checks.**

| Check | Result |
|---|---|
| `go test -race ./...` | pass |
| JSON Schema check (`python3 docs/schema/check.py`) | `RESULT: OK` (kept as the schema contract) |
| Phase 0 invalid fixtures in Go | 26/26 (16 schema, 10 compiler); `compiler-limit-key-changed` deferred to Phase 4 |
| Invalid-input cases (path + reason) | 96: 26 fixtures, 62 table cases, 8 malformed-JSON cases with line/column/offset |
| Index ⊇ full scan (`rapid`, independent tree evaluator) | 10,000 generated rule sets and carts, no miss; compiled matcher = tree evaluator |
| Fuzz `FuzzCompile` (no panic, typed errors, invariants, canonical round trip byte-identical) | 5 min after a 1 min run: 36.7 M executions, 203 corpus entries, no failure |
| Allocation targets enforced as tests | lookup ≤ 2 (measured 0), stage 1 = 0 per rule |

**Benchmarks.** Apple M4 (10 cores, GOMAXPROCS 10), macOS 15 (Darwin 24.6), Go 1.27.4 toolchain, module `go 1.23.0`. `go test ./internal/rules -bench . -benchtime 2s`. Single goroutine per benchmark; one `Scratch` reused per goroutine. Percentiles from per-operation samples taken after the timed loop (300 samples for prepare, 20,000 for lookup).

Fixtures (generated, fixed seeds): menu catalog of 40 categories × 10 SKUs, 10 brands, 12 tags, sizes on drink categories; rules rotate through all keyed shapes (category, SKU list, buy-x-get-y, 3-slot bundle, tiers, tags + weekday lunch eligibility, attribute, price-within-category, brand + branch, customer limit + visits). Carts: 30 lines over 6 categories, 64 distinct carts.

| Workload | ns/op | B/op | allocs/op | p50 | p95 | p99 | Target |
|---|---|---|---|---|---|---|---|
| Prepare, 500 rules (10 fallback, 20 cart-wide), 145 KB | 2,828,617 | 4,113,765 | 65,559 | 2.69 ms | **3.13 ms** | 3.98 ms | p95 < 50 ms ✓ |
| Prepare, 2,000 rules (100 fallback, 40 cart-wide), 583 KB | 11,391,876 | 17,299,463 | 263,617 | 11.33 ms | 12.67 ms | 14.13 ms | — |
| Prepare, 2,000 rules cart-wide-heavy (400 cart-wide, 20 fallback) | 10,815,368 | 16,169,529 | 243,911 | 10.68 ms | 11.18 ms | 11.49 ms | — |
| Lookup, 30-line cart, 500 rules | 3,313 | 0 | **0** | 3.29 µs | 3.58 µs | **3.96 µs** | p99 < 0.5 ms, ≤ 2 allocs ✓ |
| Lookup, 2,000 rules, 100 fallback | 5,175 | 0 | 0 | 5.21 µs | 5.63 µs | 6.25 µs | reported |
| Lookup, 2,000 rules, cart-wide-heavy | 5,273 | 0 | 0 | 5.29 µs | 5.58 µs | 5.96 µs | reported |
| Stage 1, 150 candidate rules, prepared context | 1,492 (9.9 ns/rule) | 0 | **0** | | | | 0 allocs/rule ✓ |
| `NewEvalContext` (timezone, 30-line totals) | 27.6 | 0 | 0 | | | | once per request |

Candidates per lookup: 189 of 500 (representative), 773 of 2,000 (100 fallback), 958 of 2,000 (cart-wide-heavy). The representative fixture is denser than ALGORITHM §4's "3–8 matching rules per cart": its brand and tag rules match about one item in ten, and 30 lines cover every brand. That makes the lookup and stage-1 figures conservative; Phase 2 benchmarks must use the same fixtures.

**Raw results.** `docs/results/phase-1/` (`scripts/verify.sh phase-1 --set-baseline`, 6 runs per benchmark, 60 s fuzz), which is also the first benchmark baseline. Its 205 fuzz-corpus inputs are kept in `internal/rules/testdata/fuzz/FuzzCompile/`. The figures in the table above come from the earlier single run; the stored run agrees within noise (see `bench-summary.txt`). The first stored run exposed that percentiles were sampled once per process, so repeated runs showed zero variance; they are now sampled in every run.

**Unmet targets.** None.

**Notes for later phases.** `Snapshot.Rule` returns read-only pointers by contract (Go has no const); Phase 2 must not mutate them. Phase 4 runs the history fixture and owns activation. The Phase 0 commit hashes in `PHASES.md` predate the history rewrite and are stale.
