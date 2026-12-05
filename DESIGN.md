# P3 Promotion and Pricing Engine — Design

One restaurant chain, 50 branches, one currency (single tenant, [ADR 0005](docs/decisions/0005-single-tenant-and-availability.md)). Marketing composes promotions as typed JSON and publishes them without a release. The app and till get the same price for the same cart, versions and facts. Go, PostgreSQL 16, Docker Compose, k6.

Detail: [algorithm](docs/ALGORITHM.md) · [database](docs/database.md) · [API](docs/api.md) · [security](docs/security.md) · [decisions](docs/decisions/README.md) · [traceability](docs/traceability.md) · [schema](docs/schema/rule.v1.schema.json)

## Architecture

```text
 App / till services ──┐            ┌── Marketing (SSO, roles)
 (service + customer   │            │   drafts · validate · simulate · publish · revoke
  tokens)              ▼            ▼
                 ┌─────────────────────────┐   control plane: serialised publish,
                 │ Gateway                 │   prepare → activate → pointer swap
                 │ auth · rate limit ·     │   data plane: stamps (rule v, catalog v, time)
                 │ version stamp · routing │
                 └───────┬─────────┬───────┘
                         ▼         ▼            (internal network, gateway-signed)
                  Replica A     Replica B   compiled rules + catalog + customer facts in memory
                         │         │         pricing never reads the DB
                         ▼         ▼
                 PostgreSQL 16: versions · quotes · orders · claims · visits · refunds · audit
```

**Data plane** prices carts; **control plane** manages promotions, including **draft simulation** — the Level 3 feature ("what would last week's orders have cost under this draft?"). Simulation and replay run on separate bounded pools so marketing work cannot raise quote latency.

## Rule model

A promotion = **eligibility** (stage 1) + **pattern slots** (stage 2) + **benefit** + **requires** (stage 3) + **policy**. The six Aptos rule types are templates of this model; tiers, spend-X-get-Y and combos need no code ([ADR 0001](docs/decisions/0001-typed-composable-rules.md)). Every condition is classified into a stage at publish, or the rule is rejected; complexity limits are enforced at publish. One central compatibility table decides which promotions may share units and carts ([ALGORITHM §2](docs/ALGORITHM.md#2-compatibility-policy-the-single-source-of-truth)).

## Pricing

Index → stage-1 filter → exact branch-and-bound over per-unit state with safe bounds and a greedy incumbent (`search_version = 3` enables `opt.unitclass` and `opt.decompose` by default after oracle verification; `opt.memo` and `opt.dominance` remain future flags) → stage-3 and order stage → deterministic tie-break → integer largest-remainder allocation → canonical trace. Optimality unproven within 35 ms / 200k work units → `503 search_budget_exceeded`, never a worse price ([ADR 0004](docs/decisions/0004-exact-search-explicit-failure.md)). Prices come from a pinned catalog version, never from the client ([ADR 0006](docs/decisions/0006-trusted-catalog-prices.md)).

## Consistency

| Concern | Guarantee and mechanism |
|---|---|
| Publish | Prepare on every replica (same checksum) → durable pointer commit → gateway pointer swap. **The swap is the linearization point**; the durable pointer is recovery state. Failed prepare keeps the old version. Idempotent by publish ID ([ADR 0003](docs/decisions/0003-gateway-and-publish-linearization.md)). |
| Version isolation | Every quote is stamped once at admission and pinned to one immutable rule set and catalog. |
| Replay | Saved priced cart, facts, time, rule/catalog/**semantics** versions and work budget; separate 2 s deadline; unaffected by checkout expiry. Retries reuse the gateway stamp, never re-stamp. |
| Customer limits | Claimed only at checkout ([ADR 0002](docs/decisions/0002-claim-at-checkout.md)): operation row → customer row `FOR UPDATE` → quote row → reprice at `clock_timestamp()` with fresh facts → order, claim, visit in one transaction. Changed price → 409 with revised quote and reason. |
| Duplicates | Idempotency keys per principal and scope; one order per quote (`UNIQUE quote_id`); one refund per unit (`UNIQUE` unit key). |
| Customer facts | Authoritative at checkout, provisional while quoting: revisioned snapshots, LISTEN before load, 60 s reconciliation, `facts_unavailable` distinct from zero visits. |

| Failure (injected in `harness/chaos`) | Expected result |
|---|---|
| Malformed or over-complex rules | Whole version rejected with every error and its JSON path |
| Replica dies during quote / prepare | Quote rerouted with its stamp; failed prepare keeps the active version |
| Gateway dies between pointer commit and swap | Restart reads the durable pointer before admitting; no mixed versions |
| 200 concurrent redeems, one customer, two replicas | Exactly one promoted order; others 409 with `limit_used` |
| Lost response / Postgres restart mid-transaction | Rolled back, or retry returns the stored result |
| NOTIFY lost | Reconciliation corrects the cache; checkout unaffected |
| Database down | Quotes fail (durable write required); state never half-written; replicas stay up with snapshots |
| Search budget exhausted | Explicit 503, counted and alerted |

## Latency budget (end-to-end p95 < 50 ms at 200 req/s, 500 rules, 30-line carts)

| Gateway | Decode | Queue (worker pool) | Candidates | Eligibility | Optimizer | Allocation + trace | Quote write | Encode | Headroom |
|---|---|---|---|---|---|---|---|---|---|
| 1 ms | 1 ms | 2 ms | 0.5 ms | 0.5 ms | 25 ms (typical ≪ 5) | 1 ms | 8 ms | 0.5 ms | 10.5 ms |

Each stage has a benchmark and a histogram metric; CI fails on a > 20 % regression. Targets are reported as measured or **unmet** with a profile and fix — never estimated.

## Trade-offs and limits

- Exact search costs exponential time in the worst case; bounded by publish-time limits, simulation and explicit failure rather than heuristics.
- Single gateway and Postgres primary are availability limits of this deployment; production path in ADR 0005.
- Quote eligibility may lag a redemption on the other replica by the notify/reconcile delay; checkout is always authoritative.
- Claims are not restored on cancellation; refunds use stored unit amounts only.

Build order and acceptance gates: [docs/PHASES.md](docs/PHASES.md).
