# Phase 4 — Persistence, versioning and replay

[← All phases](../PHASES.md)

| Item | Value |
|---|---|
| Status | ☑ |
| Result / commit | 200/200 replay; quote-write p95 3.4–4.7 ms at 200 req/s · commit: owner |

## Goal and scope

Store immutable rule and catalog versions, persist every input and output needed to reproduce a quote, and replay historical quotes exactly. Use PostgreSQL 16 through `pgx/v5`.

Use `migrations/` for SQL, `internal/postgres` for queries and transactions, `internal/quotes` for quote creation and replay, and `internal/control` for the database side of publishing. Add `p3 migrate` under `cmd/p3`. In `internal/rules`, add a way to pass resolved business time (weekday, minute of day) into `EvalInput` instead of deriving it from a `time.Location` (§5); the package stays pure. Catalog decoding and validation live in `internal/catalog` (pure, like `internal/rules`); the load test is `harness/quoteload`, and `harness/generator` gains the matching menu catalog (`CatalogJSON`).

Design changes this phase owns, made in `docs/database.md` with the code: `publish_requests` (payload fingerprint, expected epoch, version pair, recorded outcome); quotes unique on `(caller_scope, request_id)` with `request_fingerprint`; saved resolved business time; the activation transaction in §5.

Phase 5 implements checkout, claims, and refunds using the schema created here. Phase 6 adds HTTP, authentication, simulation, signed open prices, and gateway routing. Phases 6–8 verify activation and recovery across replicas. Backup and restore are verified in Phase 7.

## Deliverables

### 1. Schema and migrations

- Create the tables, constraints, and triggers specified in `docs/database.md`, including the tables used by later phases.
- Embed ordered SQL migrations and record each applied migration and its checksum. Hold a session-level PostgreSQL advisory lock on one dedicated connection throughout migration.
- Commit each migration together with its applied record. A failed migration rolls back without marking itself applied. Reapplying an unchanged migration is a no-op. A checksum mismatch on an applied migration returns an error.
- Enforce immutable version contents and immutable quote snapshots in PostgreSQL. Allow only the documented quote status transition `open → redeemed` while preserving the original inputs, totals, allocations, and trace.

### 2. Catalog versions

- Define `catalog.v1` in `docs/schema/`. Include the business timezone and each SKU's category, brand, tags, attributes, and branch prices.
- Validate identifiers, timezone, and price range. Prices are integer minor units from **0 through 10¹⁰**, matching Phase 3. Enforce the same range with a `catalog_prices` CHECK constraint.
- Store a canonical catalog payload and SHA-256 checksum. Keep `catalog_versions`, `catalog_items`, and `catalog_prices` immutable after publication.
- Build a priced cart from a pinned catalog version, branch, and SKU quantities. Return an input error (`unknown_sku`) for an unknown SKU or a missing branch price. Preserve the original line order for deterministic settlement.

### 3. Publish and activation

- **Prepare.** Validate and compile rules or validate the catalog. Persist the immutable version and a prepared request with its `publish_id`, payload fingerprint, and expected active epoch. A matching retry returns the recorded state. Reuse of the ID for different input is rejected (`422 idempotency_key_reused`).
- **One side or both.** A publish may change the rule set, the catalog, or both. The side it does not change keeps the currently active version; the activation still increments the epoch.
- **Prepare hook.** Check that the version pair can be loaded and verified before activation. Use an in-process hook in Phase 4. Phase 6 connects the hook to replicas.
- **Activate.** In one transaction, lock the publish request and active pointer. Return the recorded outcome for a completed matching retry. For a new activation, require the expected epoch to match the active epoch. Reject a stale prepare (`409 version_conflict`) so it can be prepared again against the current epoch.
- Under the activation lock, recheck `promotion_ids`. Retired IDs cannot reappear, and an existing rule cannot change its `limit_key`. Register new IDs and retire dropped IDs when activation commits. An abandoned prepare leaves the live registry and active pointer intact.
- Commit the new rule and catalog version pair, `epoch + 1`, the completed publish outcome, and the audit entry together. Failed validation, a failed hook, or a crash before commit leaves the active pair unchanged.
- If the commit succeeds but the response is lost, the same `publish_id` returns the recorded version and epoch. Recovery resolves the durable pointer before admitting requests. The gateway cutover and replica readiness protocol are verified in later phases.

### 4. In-memory version store

- Serve the active rule and catalog pair through an immutable atomic pointer. In-flight quotes keep their pinned snapshots during a swap.
- A live quote whose stamped pair is not resident loads it from the database before pricing (`docs/database.md` §5: just after a publish a replica can be one version behind the gateway). A version that cannot be loaded is a version-unavailable error, never pricing with another version.
- Load historical versions on demand for replay. Coalesce concurrent loads of the same version. Bound the LRU to **8 historical rule versions and 8 historical catalog versions**. Measure active and in-flight snapshots separately from cached entries.

### 5. Write-once quotes and retry behavior

- Accept a stamp containing request ID, pinned rule and catalog versions, pricing semantics version, search version, evaluation time, and work budget. Take customer facts and revocation inputs from the supplied providers.
- Scope the request ID to the caller and bind it to a fingerprint of the normalized request, including branch, channel, customer, and ordered SKU lines. Use the supplied caller scope in Phase 4. Phase 6 derives the request ID from the authenticated caller and its `Idempotency-Key`.
- On a matching retry, return the saved result. Reject a reused request ID with different input (`422 idempotency_key_reused`). Preserve the original stamp on internal reroutes.
- Before pricing, normalize the evaluation time to the stored precision. Resolve the business-time values pricing reads (local weekday and minute of day) and pass them to pricing through `EvalInput`; also resolve the local date and business month for audit. Save all of them with the UTC evaluation time and timezone ID.
- Persist the quote in one write. Save the priced lines and attributes, facts snapshot and revision, facts availability, revocations, pinned versions and work budget, expiry, totals, canonical trace and hash, and per-unit allocations. Store the response fields needed to return the original quote on retry.
- Use `ON CONFLICT` on the scoped request ID to handle concurrent duplicates. If the insert loses, read the existing row in a subsequent `READ COMMITTED` statement, verify the fingerprint, and return the stored quote. Both matching requests return the same `q_`-prefixed quote ID, total, and trace.

### 6. Historical replay

- Rebuild the pricing input from the saved priced cart, evaluation time, resolved business time, customer facts, and revocation snapshot. Use the recorded rule, catalog, pricing semantics, and search versions and work budget.
- Select the evaluator and trace encoder for the recorded semantics version. Replay passes the saved business time, never re-deriving it from the timezone, so changes to timezone data cannot alter historical eligibility.
- Use a **2 s deadline** that covers historical version loading and repricing. Compare the recomputed total and canonical trace hash with the stored values. Report a mismatch explicitly.
- Return `replay_unsupported` for unsupported recorded semantics or search versions. Quotes past `redeem_by` remain replayable.

## Correctness acceptance

- [x] Direct SQL tests exercise the constraints and triggers in `docs/database.md` and identify the constraint or trigger that rejected each invalid write.
- [x] Normal application writes cannot change immutable rule and catalog versions or quote snapshots. Only the documented quote status transition succeeds.
- [x] Catalog fixtures cover valid input, invalid fields, missing SKU and branch prices, and prices above 10¹⁰. Both validation and the database reject an out-of-range price.
- [x] Failed prepare, failed prepare hook, and a failure before activation commit leave the active pair and epoch intact. Concurrent prepares against the same epoch cannot both activate. Test retired IDs and changed `limit_key` values after a competing publish. A rules-only and a catalog-only publish each keep the other side's version.
- [x] Matching publish retries create one outcome and increment the epoch once. A conflicting retry is rejected. A retry after a committed activation with a lost response returns the recorded outcome.
- [x] Matching concurrent quote retries create one row and return the same saved quote. Reusing the scoped request ID with different input returns `idempotency_key_reused`.
- [x] A live quote stamped with a version that is not resident loads it and prices with it; an unloadable version returns version-unavailable.
- [x] Concurrent in-process publishing and quoting preserve one coherent rule and catalog version pair per quote. Stored quotes reproduce their totals and hashes.
- [x] **200/200 historical quotes** replay across at least three rule versions and two catalog versions. Include expired, missing-facts, and subsequently revoked cases, plus a **business-time boundary case**: a quote evaluated just before local midnight under a `day_of_week` or `time_of_day` rule replays to the same total and hash after its timezone's offset rules are replaced (simulated with a substitute `time.Location`). Unsupported versions return the documented error.
- [x] Reapplying migrations is a no-op. Concurrent migrators leave one consistent schema. A failed migration leaves no partial change or applied record.
- [x] PostgreSQL 16 integration tests run against Docker during `scripts/verify.sh phase-4`. Database unavailability is reported as a failed verification.

## Latency and execution acceptance

- [x] **Quote-write p95 below 8 ms at 200 requests/sec** on representative 30-line carts for at least 60 seconds. Measure from pool acquisition through durable write completion. Report pool wait, database write time, pricing time, successful throughput, and errors separately.
- [x] Report cold load-and-compile time for 500-rule and 2,000-rule versions, replay cache hit rate, and peak LRU entries. Verify coalescing on concurrent loads.
- [x] Report cold and warm replay p50/p95/max and deadline failures. Include historical version loading in cold replay timing.
- [x] Compare quote latency with and without concurrent publishes on matched workloads. Report the run-to-run variation and run race tests on the version store.
- [x] Report `ns/op`, `B/op`, and `allocs/op` for priced-cart construction and the quote-write path. Compare `BenchmarkPrice` and `BenchmarkSettle` with a comparable Phase 3 run (`docs/results/phase-3/bench.txt`) using the documented 20% regression threshold. Mark the comparison incomplete if the baseline is unavailable or the runs are incomparable.

## Prompt

Implement Phase 4 using this file and the Phase 0–3 contracts. Run the migration, constraint, catalog, publish, retry, and replay tests against PostgreSQL 16. Run the quote-write load test, replay benchmarks, and `scripts/verify.sh phase-4`. Update `docs/PHASES.md` with the observed results and any incomplete checks. The project owner commits and records the hash.

## Result

Verification: `scripts/verify.sh phase-4` (Apple M4, 10 cores, Go 1.27.4 toolchain with the `go 1.23` directive, PostgreSQL 16.16 in Docker). Raw output: `docs/results/phase-4/`.

- **Files.**
  - New: `migrations/` (`0001_schema.sql`, `embed.go`), `internal/catalog`, `internal/postgres` (`db.go`, `migrate.go`, `publish.go`, `quotes.go`, `pgtest/`), `internal/control`, `internal/quotes` (`store.go`, `quote.go`, `replay.go`), `cmd/p3`, `harness/quoteload`, `harness/generator/catalog.go`, `docs/schema/catalog.v1.schema.json`, `docs/schema/catalog/`.
  - Changed: `internal/rules/plan.go` (`BusinessTime`, `ResolveBusinessTime`), `docs/schema/check.py`, `scripts/verify.sh` (PostgreSQL container, `P3_REQUIRE_DB=1`, load step), `docs/database.md`.
- **Constraints.**
  - 30 direct SQL cases, each matched to the constraint or trigger that rejected it: immutable versions, catalog price range and foreign keys, single-row pointer with epoch + 1, `limit_key` immutability and no un-retire, quote write-once (only `open → redeemed`), totals reconciliation, quote ID format, credential lifetime, append-only audit, visit counts.
  - The allowed transitions are tested separately.
- **Migrations.** Twice is a no-op; 6 concurrent migrators apply each file once; a failed migration leaves no table and no record; a changed applied file is an error.
- **Catalog.** Example and 10 invalid fixtures (schema and decoder), price limits, canonical order, priced lines with unknown SKU and missing branch price; `FuzzDecode` 60 s clean.
- **Publish.**
  - First activation needs both sides.
  - Retries return the recorded outcome; a reformatted payload counts as the same payload; a different payload is rejected (`ErrIdempotency`).
  - A crashed prepare resumes on retry.
  - Rules-only and catalog-only publishes each keep the other side.
  - A changed `limit_key` is rejected at `/rules/0/limit_key`; a retired ID at `/rules/1/id`, including when the registry changes between prepare and activation.
  - A failed hook leaves the pointer and registry untouched.
  - 12 concurrent publishes leave no repeated or skipped epoch and none stuck prepared; 8 concurrent publishes with one ID activate once.
- **Quotes.**
  - Matching retries (including a later reroute) return the stored quote; a different input or customer under the same ID → `ErrIdempotency`; request IDs are scoped by caller.
  - 16 concurrent duplicates → 1 row, same ID, total and hash.
  - A non-resident stamped version is loaded; an unknown one → `ErrVersionUnavailable` with nothing stored.
  - 16 concurrent loads → 1 load, 15 coalesced; LRU resident 8 of 11 historical versions, peak 8.
  - Quoting during publishes: 520 quotes (verify run) over 4 version pairs, each stored with its stamped pair, all replayed.
- **Replay.**
  - 200/200 match across 3 rule and 3 catalog versions: 20 expired, 50 missing-facts, 100 revoked at creation, 4 rules revoked afterwards.
  - Business-time boundary: 20 quotes at 23:59:59.999999 London would reprice differently under substitute UTC+2 offsets, and all replay to their stored hash.
  - Unsupported semantics → `ErrUnsupported`.
  - Replay times:

    | Run | p50 | p95 | max |
    |---|---|---|---|
    | Quiet machine, cold | 0.49 ms | 4.0 ms | 8.7 ms |
    | Verify run (race detector, parallel packages), cold | 3.4 ms | 48 ms | 219 ms |
    | Verify run, warm | 3.5 ms | 47 ms | 213 ms |

    No deadline failures. Replay cache hit rate 99.2% (3 loads, 397 hits).
- **Quote-write load** (200 req/s, 60 s per run, pool 16, representative 30-line carts): target met in every run, 0 errors.

  | Run | Write-total p95 | Pool wait p95 | Pricing p95 |
  |---|---|---|---|
  | Steady #1 | 3.51 ms | 2 µs | 5.25 ms |
  | Steady #2 | 3.44 ms | 2 µs | 5.25 ms |
  | With publishes #1 | 4.66 ms | 2 µs | 6.66 ms |
  | With publishes #2 | 3.65 ms | 2 µs | 5.11 ms |

  - Write total runs from pool acquisition through durable commit. Throughput: 198.0 stored/s.
  - About 1% of carts (120 per run) end in `search_budget_exceeded` (503, not stored), matching Phase 2's 198/200 proof rate.
  - Run-to-run spread of write-total p95: 0.07 ms steady, 1.0 ms with publishes (11 publishes per run).
- **Benchmarks.**

  | Benchmark | Time/op | Memory/op | Allocs/op |
  |---|---|---|---|
  | `PricedLines` (30 lines) | 739 ns | 3,456 B | 1 |
  | `QuoteWrite` | 1.06 ms | 83 KB | 55 |
  | `Create` (full quote) | 1.79 ms | 343 KB | 3,162 |
  | `ColdLoad`, 500 rules | 4.1 ms | 4.8 MB | 74,971 |
  | `ColdLoad`, 2,000 rules | 16.7 ms | 20.2 MB | 302,167 |

  - `Price` and `Settle` against Phase 3: no significant change, geomean +0.5% (`compare-phase-3.txt`).
- **Baseline gate.**
  - The verify run flagged `Prepare/2000-cartwide-heavy` +35%, `Candidates/500-representative` +28%, `Eligible` +29% and `NewEvalContext` +29%, all with ±19–24% sample variance (noise; `Candidates` code did not change).
  - A quiet rerun (`bench-rules-rerun.txt`) cleared them: all within 5% of the baseline; `Eligible` +5.3% and `NewEvalContext` +2.6% (the business-time branch).
  - The baseline is unchanged.
- **Unmet targets:** none.
- **Commit:** owner.
