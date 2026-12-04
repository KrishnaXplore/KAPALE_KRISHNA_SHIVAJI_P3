# Build phases

Deadline: **5 Dec 2026, 10:00**. Every phase ends with something that works, a passing test and a commit. Run one phase per new session: `CLAUDE.md` loads `AGENTS.md` automatically, so prompts stay short.

**Rules for every phase**
- Commit at least every **2 hours**. Longer phases have checkpoint commits (marked ✓ below).
- Report results honestly. A missed target is reported as unmet, with evidence; it is never claimed as met.
- **The last 90 minutes (08:30–10:00) are reserved for submission** and are never used for features.

**What to cut if time runs short, in this order**
1. Phase 3 (property tests, the Level 3 bonus) goes first.
2. Then the chaos scripts in 2d. Keep the race test and the load report.
3. Never cut Level 1 (1a–1d), 2a replay, or 2c redemption.

| # | Phase | Build | Done when | Time | Status | Result / commit |
|---|---|---|---|---|---|---|
| [0](phases/phase-0.md) | Fix docs | Resolve `docs/ALGORITHM.md`, merge `design` → `main`, push | `main` on GitHub has the final design | 10 min | ☑ | docs aligned, pushed · `1f83408` |
| [1a](phases/phase-1a.md) | Rules | `internal/rules`: model for **all six rule types**, publish-time validation, compile and index | Invalid rules rejected with every error listed; every type parses and compiles | 1.5 h | ☑ | 55 tests pass (race), 94.9% coverage · `887675f` |
| [1b](phases/phase-1b.md) | Search | `internal/pricing`: greedy, brute force, branch-and-bound, tie order, **supporting every rule type** (percent, amount, bxgy, bundle, threshold, Nth visit, 30-day limit via facts) | $34 trap passes; B&B = brute force on random small carts covering every rule type. ✓ checkpoint after greedy + brute force; ✓ after B&B | 3 h | ☐ |  |
| [1c](phases/phase-1c.md) | Money + trace | Allocation (largest remainder), trace format, reason codes | 333/333/334 and the 666 refund; allocations sum exactly; 1,000 runs give identical traces | 1.5 h | ☐ |  |
| [1d](phases/phase-1d.md) | Golden carts | **Local regression pack:** 40 carts we write in `internal/pricing/testdata/` (8 greedy traps, all worked examples). If Aptos supplies its **official golden pack**, add a runner for it and report its results separately. | Local pack: 40/40 pass. Official pack: result reported on its own line, or "not supplied" → **Level 1 done** | 1.5 h | ☐ |  |
| [2a](phases/phase-2a.md) | Service | Postgres schema, replica HTTP API, quote persistence, replay, `compose.yaml`, `Dockerfile` | `docker compose up` works; quote → replay matches. ✓ checkpoint after schema + persistence; ✓ after Compose | 2.5 h | ☐ |  |
| [2b](phases/phase-2b.md) | Gateway + publish | Version stamping, prepare/activate, readiness, retry | Publish while **concurrent quote requests** run (a Go test or script, not k6); every quote has one version | 1.5 h | ☐ |  |
| [2c](phases/phase-2c.md) | Checkout + refunds | Customer lock, claims, 409 revised quote, idempotency, unit refunds | 200-way race: exactly 1 promoted order; no double refund | 2 h | ☐ |  |
| [2d](phases/phase-2d.md) | Harness + load | Generator, invariant checker, k6 script, chaos scripts; **repeat the publish-mid-load test at full k6 load** | p95 reported with achieved rate and errors. If p95 ≥ 50 ms: **marked unmet**, profile captured, fix identified → **Level 2 done** either way, with an honest status | 2 h | ☐ |  |
| [3](phases/phase-3.md) | Property tests *(first to cut)* | `rapid` allocation and refund properties | Pass → **Level 3 done** | 45 min | ☐ |  |
| [4](phases/phase-4.md) | **Submission buffer** (final 90 min) | Clean-clone `docker compose up` check, README (run, measured results, known limits, next week), final DESIGN check, zip, send | `KapaleKrishnaShivaji_P3.zip` sent to hr.india@aptos.com | 90 min | ☐ |  |

Total ≈ 18 h before breaks and debugging, so it is tight. Cut in the order above rather than eating into the buffer. Sleep between 2b and 2c rather than writing the concurrency code tired.

## Phase prompts (copy one per new session)

- **1a:** Phase 1a. Read docs/ALGORITHM.md §1. Build internal/rules: model for all six rule types, validation, compile/index. Add tests, run `go test ./internal/rules`, commit, report briefly.
- **1b:** Phase 1b. Read docs/ALGORITHM.md §1–2. Build the search in internal/pricing supporting every rule type: greedy incumbent and brute-force oracle first (commit), then branch-and-bound and tie order (commit). Test the $34 trap, and B&B vs brute force on random small carts covering every rule type. Report briefly.
- **1c:** Phase 1c. Read docs/ALGORITHM.md §3. Add allocation, trace and reason codes in internal/pricing. Test 333/333/334, the 666 refund, exact sums and 1,000 identical runs. Commit, report briefly.
- **1d:** Phase 1d. Read INSTRUCTIONS.md §3 and docs/ALGORITHM.md §4. Write the local regression pack of 40 carts in internal/pricing/testdata (8 greedy traps, all worked examples) with a table test, plus a runner that can load an official pack if one is supplied. Commit, report briefly.
- **2a:** Phase 2a. Read DESIGN.md (Data model; Quote and replay). Build internal/postgres and internal/quotes, then commit. Then build internal/httpapi, cmd/p3 replica mode, compose.yaml and Dockerfile, then commit. Test quote → replay. Report briefly.
- **2b:** Phase 2b. Read DESIGN.md (Publish). Build internal/gateway and cmd/p3 gateway mode. Test a publish while concurrent quote requests run: one version per quote. Commit, report briefly.
- **2c:** Phase 2c. Read DESIGN.md (Checkout; Refund). Build internal/checkout. Test the 200-way race (distinct quotes and keys), retries and overlapping refunds. Commit, report briefly.
- **2d:** Phase 2d. Read docs/ALGORITHM.md §4 and the DESIGN.md failure table. Build harness/ (generator, invariant checker, k6 script, chaos scripts). Run the load test with a publish mid-load. Report p95, achieved rate and errors; if p95 ≥ 50 ms, mark it unmet and capture a profile and fix. Commit, report briefly.
- **3:** Phase 3. Read docs/ALGORITHM.md §3–4. Add `pgregory.net/rapid` property tests for allocation and refunds. Commit, report briefly.
- **4:** Phase 4. From a clean clone, run `docker compose up` and the tests. Update README.md (run commands, measured results, known limits, next week). Check that DESIGN.md matches what was built. Report briefly.

Each phase has its own file in [`docs/phases/`](phases/) with scope, pass condition, prompt and result.

After each phase: check its "Done when" yourself, tick ☑, write the test result and commit hash in **Result / commit** here and in its `docs/phases/phase-<n>.md`, and commit.

Shortest prompt for any phase: **"Do Phase 1a from docs/PHASES.md."** The detailed prompts above are optional.
