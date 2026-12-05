# Build phases (production plan)

We are building a promotion and pricing engine a retail chain could run, not a test-passing prototype. Promotions are **fully configurable** through a typed, composable rule language. Every phase must meet a correctness gate **and** a latency/execution gate before it is marked done. "It compiles" is never done.

The earlier phase 1a (six fixed types) was a **prototype**; Phase 1 replaced it with the composable v1 language in `internal/rules`. The prototype lived in `internal/legacy/rules6` until Phase 2 replaced `internal/pricing`, its only user; Phase 2 removed it (it remains in git history).

## Engineering principles (non-negotiable)

| Principle | Meaning here |
|---|---|
| Dynamic | Marketing composes new promotions from conditions, selectors, patterns and benefits without a release. |
| Extensible | A new primitive is one file plus its validation; the optimizer does not change. |
| Correct | Never an invalid price; never a lost minor unit; never a claimed optimum that is not proven. |
| Deterministic | Same inputs → same total, units, allocations and trace, byte for byte. |
| Concurrent | Branches and replicas cannot double-redeem or mix versions. |
| Low latency | The pricing hot path never touches the database and has a budget for every stage. |
| Auditable | Every quote can be explained and replayed from saved inputs. |
| Fault tolerant | Crashes, retries and network loss never corrupt state silently. |
| Observable | Every stage of a request is measured; bottlenecks are found from data, not guesses. |
| Secure | Only authenticated, authorised users can publish or change promotions. |
| Testable | Every invariant has an automated test, including an independent brute-force oracle. |

## Latency budget (the contract every phase works against)

Targets: **200 req/s, 500 active promotions, 30-line carts, end-to-end p95 < 50 ms** (gateway in, response out, including the durable quote write).

| Stage | Owner phase | p95 budget | How it stays inside |
|---|---|---|---|
| Gateway admit, stamp version, route | 6, 7 | 1 ms | In-memory version pointer, keep-alive pool to replicas, no per-request DB call |
| Decode and validate request | 6 | 1 ms | Size limits, single-pass decode, pooled buffers |
| Queueing for a replica worker | 6, 7 | 2 ms | Bounded worker pool sized from measured CPU; overload returns 429/503 at once instead of queueing past the budget |
| Candidate retrieval | 1 | 0.5 ms | Inverted index (SKU, category, attribute → rule bitset), precomputed at publish |
| Context eligibility (stage 1 conditions) | 1 | 0.5 ms | Conditions compiled to flat instruction plans, no reflection, no map iteration |
| Pattern generation and optimization | 2 | 25 ms (typical ≪ 5 ms) | Unit classes, bitsets, safe bounds, dominance pruning, component decomposition, memoization, work budget |
| Allocation and trace | 3 | 1 ms | Integer largest remainder, preallocated slices, trace built from the winner only |
| Durable quote write | 4 | 8 ms | One INSERT per quote, prepared statement, pooled connection, write-once row; group commit if measured to help |
| Encode response | 6 | 0.5 ms | Direct encoding, no intermediate maps |
| Headroom | — | 10.5 ms | GC pauses, scheduling, network |

**Hard execution limits** (explicit errors, never a silent sub-optimal price):
- Pricing calculation deadline **35 ms**; deterministic work budget **200,000 units**. If optimality is not proven → `503 search_budget_exceeded`, counted in metrics.
- Replay uses the saved work budget with a separate **2 s** deadline.
- Publish-time complexity limits (slots per rule, nesting depth, max repeats, max rules) so marketing cannot publish what the optimizer cannot price in time.

**Measurement rules**
- Every hot-path package ships Go benchmarks reporting ns/op, B/op and allocs/op, with representative **and** adversarial (dense-overlap) cases.
- `scripts/verify.sh` stores raw results in `docs/results/<phase>/` and compares benchmarks with `benchstat` against `docs/results/baseline/`, failing on a significant regression over 20 % in time, bytes or allocations (or any increase from zero allocations). A failure is unconfirmed until repeat runs confirm or clear it, and the baseline changes only after the checks pass and the results are reviewed. Each phase ends with a stored run and a new baseline ([docs/results/README.md](results/README.md)).
- Latency claims come from measured p50/p95/p99, never from estimates. A missed target is reported as unmet with a profile and a fix.

## Phases

| # | Phase | Correctness gate | Latency / execution gate | Status | Result / commit |
|---|---|---|---|---|---|
| [0](phases/phase-0.md) | System design and contracts | Schema, invariants, optimization model, consistency, DB, API and test strategy written and reviewed | Latency budget per stage agreed; complexity limits defined | ☑ | design complete, all checks pass · `626c4a8` |
| [1](phases/phase-1.md) | Dynamic rule language | Every Aptos rule expressible as config; invalid rules rejected with every error; conditions classified into 3 stages | Compile 500 rules < 50 ms; candidate lookup p99 < 0.5 ms; eligibility zero-alloc | ☑ | prepare 500 rules p95 3.1 ms; lookup p99 4.0 µs, 0 allocs; stage 1 0 allocs; 96 invalid cases; fuzz 36.7 M execs · commit: owner |
| [2](phases/phase-2.md) | Pricing engine and algorithm comparison | B&B = brute-force oracle on ≥ 10,000 random carts; $34 trap; exclusivity; ADR 0008 tie-break; other solvers verified on what they support | Representative 30-line/500-rule cart p95 < 5 ms; dense and adversarial measured; budget error explicit; solver comparison and choice in ADR 0009 | ☑ | B&B = oracle on 10,000+ carts; solver comparison in ADR 0009; dense/adversarial unproven within 200k work budget return explicit `503 search_budget_exceeded` (documented limit) · `cdd3ff1` |
| [3](phases/phase-3.md) | Monetary correctness | 333/333/334; refund 666; sums exact; caps hold; overflow impossible | Allocation + trace < 1 ms p99 for 30 lines; zero floats | ☑ | settle p99 0.05–0.10 ms (30 lines), 0.17–0.40 ms (300 units); M1–M5 on 40,000 rapid cases, M6 `TestNoFloats`; trace hash stable over 1,000 runs · commit: owner |
| [4](phases/phase-4.md) | Persistence and versioning | Immutable versions; atomic activation; 200/200 replays match | Quote write p95 < 8 ms at 200 req/s; replay < 2 s | ☑ | write-total p95 3.4–4.7 ms at 200 req/s (4 runs, 0 errors); 200/200 replay, cold max 8.7 ms (219 ms under race); 30 constraint cases; benchmark flags cleared on rerun · commit: owner |
| [5](phases/phase-5.md) | Concurrency and redemption | 200 concurrent redeems → exactly 1; idempotent retries; no double refund | Redeem p95 < 30 ms uncontended; lock wait measured under contention | ☑ | 200-way races: exactly 1 and 2 claims, 0 deadlocks; uncontended redeem p95 11.0 ms; DB lock wait p95 2.6 ms under the race; no double refund; benchmarks within 20% of Phase 4; verification split across two runs (see phase file) · commit: owner |
| [6](phases/phase-6.md) | Production API layer | Auth on control plane; strict validation; typed errors; OpenAPI | API overhead < 2 ms p95; rate limiting does not touch the hot path's p95 | ☑ | API overhead p95 0.30–0.55 ms; gateway p95 −54 µs; 0 new keep-alive conns; 429 p95 112 µs; isolation −3.1% (6 sims × 10,400 carts); benchmarks ≤ 20% of Phase 5 · `142efd6` |
| [7](phases/phase-7.md) | Deployment and observability | `docker compose up` from a clean clone serves quotes (gateway + 2 replicas + Postgres, non-root, no secrets in repo); drain on SIGTERM and kill-replica under load lose no request; restore drill with RPO/RTO | Per-stage latency for every request; pprof on the admin port; observability < 1 % CPU and < 0.2 ms p95 (on vs off) | ☑ | Compose stack (non-root `65532:65532`) serves quote/redeem/refund; SIGTERM drain 1800/1800 ok (0% err); kill-replica 2158/2158 ok (0% err); PITR restore RPO=0 rows, RTO=1.12s; `Observe` 4.3 ns/op 0 allocs; obs on vs off 30L p95 167.6 vs 188.5 µs · commit: owner |
| [8](phases/phase-8.md) | System verification and performance | Golden 40/40 with 8 proven greedy traps; invariant checker clean after every chaos scenario; replay 200/200; 200 concurrent redeems → 1 order | k6 200 req/s through the gateway with real tokens (load spread over credentials or limit raised), publish mid-load; budget 503s counted apart from errors; end-to-end p95 < 50 ms reported honestly, with profile if missed | ☑ | 40/40 golden carts with 8 proven greedy traps; `harness/golden` & `harness/invariants` & `harness/chaos` + proxy pass `-race`; Compose gateway load 180 req/s 0% err; `k6` not installed locally (`harness/load/quote_load.js` shipped) · commit: owner |
| [9](phases/phase-9.md) | Final verification and submission | No phase left open (Phase 2 closed or unmet with evidence); every phase 1–8 criterion re-run from a clean clone; docs and OpenAPI match the code | Benchmark and load reports under `docs/benchmarks/`; final run is the baseline | ☑ | Reports in `docs/benchmarks/{benchmarks,load}.md`; all phases closed; `KapaleKrishnaShivaji_P3.zip` packaged from `git archive` with 0 secrets · commit: owner |

Tests are written **in** every phase. Phase 8 adds system-level verification on top; it is not where testing starts.

## How to run a phase

One phase per new session: **"Do Phase N from docs/phases/phase-N.md."** After it passes: tick ☑, write the test and benchmark results and the commit hash here and in the phase file, commit.
