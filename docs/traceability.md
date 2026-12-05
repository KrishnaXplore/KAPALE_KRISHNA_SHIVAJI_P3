# Requirement traceability

Every Aptos requirement and every review gap maps to a mechanism and the test that proves it. "Phase" is where the test lands. Status is design coverage only until the test passes.

## Aptos requirements

| Requirement | Mechanism | Test | Phase |
|---|---|---|---|
| % / fixed off item or category | target slot + `percent_off` / `amount_off` | golden carts; oracle | 1, 2 |
| Buy X get Y (cheapest free) | qualifier + target slot, `pick: cheapest` (ALGORITHM §3) | golden carts for every §3 case | 2 |
| Bundle price | N slots + `bundle_price` | golden carts; oracle | 2 |
| Order spend threshold | empty pattern + `requires.items_subtotal` | threshold-after-items golden cart | 2 |
| Nth visit in month | `customer.visits_this_month` + ADR 0007 | facts-driven golden carts; checkout revalidation | 2, 5 |
| Once per customer per 30 days | `customer_limit` + checkout claim | 200-way race | 5 |
| One non-stackable promotion per unit | compatibility policy (ALGORITHM §2) | oracle; $34 trap | 2 |
| Exclusivity groups, priorities | policy + tie-break (ADR 0008) | exclusivity and tie golden carts | 2 |
| Lowest total, deterministic, trace | exact B&B; canonical trace + hash | oracle ≥ 10k; 1,000-run determinism | 2, 3 |
| Versioned, atomic publish across replicas | gateway stamping + prepare/activate (database.md §5) | publish mid-load; no mixed versions | 4, 8 |
| Replay matches | saved inputs + versions + budget | 200/200 replays | 4, 8 |
| Exact spread, partial return | largest remainder; stored unit `paid` | 333/333/334, 666; `rapid` M1–M5 | 3 |
| Limits under same-second concurrency | customer row lock (database.md §3) | 200-way race across replicas | 5 |
| p95 < 50 ms, 30 lines, 500 rules, 200 req/s | per-stage budget (DESIGN.md) | stage benchmarks (`docs/benchmarks/benchmarks.md`); load & k6 report (`docs/benchmarks/load.md`, `harness/load/quote_load.js`) | 1–8 |
| Pricing does not block on DB | in-memory compiled rules, catalog, facts | benchmarks run with DB down | 2, 7 |
| Claim reservation and abandonment | claim at checkout (ADR 0002) | abandoned quote leaves no claim | 5 |

## Review gaps (phase 0)

| # | Gap | Resolution | Test | Phase |
|---|---|---|---|---|
| 1 | Same quote redeemed with two keys | lock quote row; `orders.quote_id UNIQUE` | two keys, one quote → one order | 5 |
| 2 | Client-supplied prices | versioned catalog; signed open prices (ADR 0006) | price in request → 400 | 4, 6 |
| 3 | Arbitrary customer ID | customer from verified token (security.md §3) | mismatched token → 403 | 6 |
| 4 | Stale `now()` after lock wait | `clock_timestamp()` after locks | lock-held-past-expiry test | 5 |
| 5 | Permissions, refund ownership | roles (security.md §4) | role matrix tests | 6 |
| 6 | Emergency revocation | `revocations` table; reprice at checkout | revoked rule → 409 `revoked`; replay unchanged | 4, 5 |
| 7 | Rule ID reuse to dodge limits | ID registry; immutable `limit_key` | reuse/rename rejected | 4 |
| 8 | DB constraints | database.md §1 | constraint tests bypassing app code | 4 |
| 9 | Stale customer cache | revisions, snapshot load, reconciliation, `facts_unavailable` | dropped NOTIFY corrected by reconciliation | 5 |
| 10 | Visit vs order | ADR 0007 | two orders → two visits | 5 |
| 11 | Money invariants | M1–M6 (ALGORITHM §5); `pricing.CheckMoney` (M1–M4), `pricing.CheckRefunds` (M5) | M1–M5: `rapid` properties (`TestMoneyProperties`, `TestMoneyPropertiesSmall`), `CheckMoney` on every oracle and golden result; M6: `TestNoFloats` (parses the pricing source for float types and literals); invariant checker over stored data | 3, 8 |
| 12 | Shutdown, limits, schema versioning, retention, backup | api.md, security.md §7, database.md §7 | drain test (`docs/results/phase-7/sigterm-drain.txt`); restore drill (`docs/results/phase-7/restore.txt`) | 6, 7 |
| — | Stackable vs non-stackable on one unit | compatibility table (ALGORITHM §2) | one golden cart per table row | 2 |
| — | Cheapest-free gaming | pool includes own qualifiers (ALGORITHM §3) | 100/200/300 → 100 free | 2 |
| — | Publish activation gap | pointer swap = linearization point (ADR 0003) | crash between commit and swap | 4, 8 |
| — | Optimizer failure rate | decomposition, memo, dominance behind flags; simulation gate | budget-error rate in load report | 2, 8 |

## Phase 0 review additions

| Item | Mechanism | Test | Phase |
|---|---|---|---|
| Invalid rules fail with actionable errors | JSON Schema + compiler errors with JSON path, problem, allowed values | `docs/schema/check.py` (16 schema cases); 11 compiler fixtures in `docs/schema/invalid/` | 0, 1 |
| Canonical checksum | defaults applied, sorted, RFC 8785 | same draft in two key orders/formats → same checksum; both replicas report it at prepare | 1, 4 |
| No rule silently skipped by the index | fallback and cart-wide lists (ALGORITHM §4) | for random carts, indexed candidates ⊇ rules that brute-force eligibility accepts | 1 |
| Replay across code changes | `semantics_version` stored per quote; frozen evaluators | replay of a quote recorded under an older semantics version; unknown version → `replay_unsupported` | 4 |
| Quote retry keeps its stamp | `quotes.request_id UNIQUE`; gateway reuses the stamp | kill replica after insert, before response → retry returns the same quote | 4, 8 |
| Speed-ups preserve answers | flags off by default; enabled on oracle evidence (ALGORITHM §4) | flag on/off: identical totals, winners, trace hashes on ≥ 10,000 carts | 2 |
| Subtotal-dependent order benefits | order options evaluated at complete candidates | golden cart where skipping an item discount keeps a threshold (5,100 → 4,600) | 2 |
| Credential lifecycle | `credentials` table, overlap rotation, revoked set (security.md §8) | revoked token rejected within 30 s; rotated HMAC `kid` accepted during overlap only | 6 |
| Draft simulation (Level 3) | control-plane simulate on a bounded pool | last-week orders repriced under a draft; quote p95 unchanged while it runs (`docs/results/phase-6/quoteload-final.txt`) | 6, 8 |
| Observability & admin endpoints | `internal/observability` (`/metrics`, `/debug/pprof/*`, `slog`, `P3-Traceparent`) | `Observe` 4.3 ns/op 0 allocs; `obs-on` vs `obs-off` (`docs/results/phase-7/obs-on.txt`, `docs/results/phase-7/obs-off.txt`) | 7 |

## Recovery and pack tests (phase 8)

| Scenario | Expected | Test / Stored result |
|---|---|---|
| Official 40-cart golden pack | all pass; reported separately from local fixtures, or "not supplied" | `harness/golden` |
| Local 40-cart regression pack | 40/40, incl. 8 greedy traps (each proven: a greedy baseline returns a higher total) and every `pick` case | `go test ./internal/pricing` (`TestGoldenGreedyTraps`) |
| Invariant checker | quotes, orders, claims, refunds, visits, operations, versions and audit rows consistent | `harness/invariants` after every chaos scenario and the load run |
| Replica killed mid-quote / mid-prepare | rerouted with the same stamp; failed prepare keeps the active version | `harness/chaos` (`docs/results/phase-8/gateway-kill-replica.txt`: 2,158 ok, 0 errors) |
| SIGTERM graceful drain | replica marks `/readyz` 503, waits `P3_DRAIN_WAIT`, drains in-flight requests | `docs/results/phase-7/sigterm-drain.txt` (1,800 ok, 0 errors) |
| Gateway killed between pointer commit and swap | restart reads durable pointer before admitting; no mixed versions | `harness/chaos` |
| Postgres restarted mid-checkout / mid-refund | rolled back; retry returns stored result | `harness/chaos` |
| NOTIFY dropped (facts and credentials listeners) | replica unready until re-subscribed; reconciliation corrects the cache within 60 s; a revoked credential is still rejected within 30 s (poll) | `harness/chaos` |
| Write responses lost (proxy cuts connections after the request) | redeem/refund retries byte-identical; one order per quote | `harness/chaos/proxy` |
| Over-limit principal | `429` for it; other principals' p95 unchanged | `harness/chaos`; Phase 6 `TestRateLimitIsolation` (`docs/results/phase-6/api.txt`) |
| Backup restore drill | restored DB passes the invariant checker; RPO/RTO measured | `harness/chaos/restore.sh` (`docs/results/phase-7/restore.txt`: RPO=0, RTO=1.12 s) |
