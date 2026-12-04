# Build phases

Deadline: **5 Dec 2026, 10:00**. Every phase ends with something that works, a passing test and a commit. Run one phase per new session: `CLAUDE.md` loads `AGENTS.md` automatically, so prompts stay short.

**Priorities if time runs short:**
1. Level 1 (1a–1d) is required to pass. Protect it above everything else.
2. Level 2: 2c (redemption race) and 2a (replay) matter most.
3. Cut Level 3 before cutting any of the above.

| # | Phase | Build | Done when | Time | Status |
|---|---|---|---|---|---|
| 0 | Fix docs | Resolve `docs/ALGORITHM.md`, merge `design` → `main`, push | `main` on GitHub has the final design | 10 min | ☐ |
| 1a | Rules | `internal/rules`: JSON model, publish-time validation, compile and index | Invalid rules rejected with every error listed; valid ones compile | 1.5 h | ☐ |
| 1b | Search | `internal/pricing`: greedy, brute force, branch-and-bound, tie order | $34 trap passes; B&B = brute force on random small carts | 3 h | ☐ |
| 1c | Money + trace | Allocation (largest remainder), trace format, reason codes | 333/333/334 and 666 refund; allocations sum exactly; 1,000 runs give identical traces | 1.5 h | ☐ |
| 1d | Golden carts | 40 carts in `internal/pricing/testdata/` (8 greedy traps, all worked examples) | All 40 pass → **Level 1 done** | 1.5 h | ☐ |
| 2a | Service | Postgres schema, replica HTTP API, quote persistence, replay, `compose.yaml`, `Dockerfile` | `docker compose up` works; quote → replay matches | 2.5 h | ☐ |
| 2b | Gateway + publish | Version stamping, prepare/activate, readiness, retry | Publish mid-load; one version per quote | 1.5 h | ☐ |
| 2c | Checkout + refunds | Customer lock, claims, 409 revised quote, idempotency, unit refunds | 200-way race: exactly 1 promoted order; no double refund | 2 h | ☐ |
| 2d | Harness + load | Generator, invariant checker, k6, chaos scripts | p95 reported (or a profile and fix) → **Level 2 done** | 2 h | ☐ |
| 3 | Property tests | `rapid` allocation and refund properties | Pass → **Level 3 done** | 45 min | ☐ |
| 4 | Finish | README (run, results, known limits, next week), final DESIGN check, zip | `KapaleKrishnaShivaji_P3.zip` sent to hr.india@aptos.com | 45 min | ☐ |

Total ≈ 17 h, with no slack. Sleep between 2b and 2c rather than writing the concurrency code tired.

## Phase prompts (copy one per new session)

- **1a:** Phase 1a. Read docs/ALGORITHM.md §1. Build internal/rules (model, validation, compile/index). Add tests, run `go test ./internal/rules`, commit, report briefly.
- **1b:** Phase 1b. Read docs/ALGORITHM.md §2. Build the search in internal/pricing: greedy incumbent, brute-force oracle, branch-and-bound, tie order. Test the $34 trap and B&B vs brute force on random small carts. Commit, report briefly.
- **1c:** Phase 1c. Read docs/ALGORITHM.md §3. Add allocation, trace and reason codes in internal/pricing. Test 333/333/334, the 666 refund, exact sums and 1,000 identical runs. Commit, report briefly.
- **1d:** Phase 1d. Read INSTRUCTIONS.md §3 and docs/ALGORITHM.md §4. Write 40 golden carts in internal/pricing/testdata (8 greedy traps, all worked examples) with a table test. Commit, report briefly.
- **2a:** Phase 2a. Read DESIGN.md (Data model; Quote and replay). Build internal/postgres, internal/quotes, internal/httpapi, cmd/p3 replica mode, compose.yaml, Dockerfile. Test quote → replay. Commit, report briefly.
- **2b:** Phase 2b. Read DESIGN.md (Publish). Build internal/gateway and cmd/p3 gateway mode. Test publish mid-load: one version per quote. Commit, report briefly.
- **2c:** Phase 2c. Read DESIGN.md (Checkout; Refund). Build internal/checkout. Test the 200-way race (distinct quotes and keys), retries and overlapping refunds. Commit, report briefly.
- **2d:** Phase 2d. Read docs/ALGORITHM.md §4 and DESIGN.md failure table. Build harness/ (generator, invariant checker, k6 script, chaos scripts). Run the load test and report p95. Commit, report briefly.
- **3:** Phase 3. Read docs/ALGORITHM.md §3–4. Add `pgregory.net/rapid` property tests for allocation and refunds. Commit, report briefly.
- **4:** Phase 4. Update README.md (run commands, measured results, known limits, next week). Check that DESIGN.md matches what was built. Report briefly.

After each phase: tick its box above, check its "Done when" yourself, and commit.
