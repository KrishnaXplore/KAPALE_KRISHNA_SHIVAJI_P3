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
| p95 < 50 ms, 30 lines, 500 rules, 200 req/s | per-stage budget (DESIGN.md) | stage benchmarks; k6 report | 1–8 |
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
| 11 | Money invariants | M1–M6 (ALGORITHM §5) | `rapid` properties; invariant checker | 3, 8 |
| 12 | Shutdown, limits, schema versioning, retention, backup | api.md, security.md §7, database.md §7 | drain test; restore drill | 6, 7 |
| — | Stackable vs non-stackable on one unit | compatibility table (ALGORITHM §2) | one golden cart per table row | 2 |
| — | Cheapest-free gaming | pool includes own qualifiers (ALGORITHM §3) | 100/200/300 → 100 free | 2 |
| — | Publish activation gap | pointer swap = linearization point (ADR 0003) | crash between commit and swap | 4, 8 |
| — | Optimizer failure rate | decomposition, memo, dominance; simulation gate | budget-error rate in load report | 2, 8 |
