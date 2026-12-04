# P3 · Promotion and Pricing Engine — Design

Go · PostgreSQL 16 · Docker Compose (1 gateway + 2 pricing replicas) · k6. Money is int64 minor units (cents).
Search, rule semantics, trace, allocation and alternatives: [`docs/ALGORITHM.md`](docs/ALGORITHM.md).

## 1. The hard core

1. **Exact best price within 50 ms.** Stacking is weighted set packing with conflicts, and greedy is wrong ($40 vs $34). We run one exact branch-and-bound search over compiled rules. Its first answer to beat is the greedy price, and its bound never underestimates the remaining savings. If the search cannot prove the optimum within its node budget, the quote **fails explicitly**; it never returns a non-optimal price.
2. **Pricing never blocks on the database.** The *calculation* reads only in-memory inputs: all versions are compiled before a replica takes traffic, and customer facts are updated through `LISTEN/NOTIFY`. The *response* then waits for the quote's PostgreSQL insert to commit, and the p95 we report includes it.
3. **Claim timing.** Quoting is read-only. The once-per-30-days claim is made at redeem with one atomic statement. A losing checkout commits nothing and gets a revised quote. An abandoned order never claimed anything.
4. **No lost cent.** Order discounts are allocated rule by rule against each line's *remaining* capacity (largest remainder, ties to the last line). The split is stored per unit, and refunds read the stored split.
5. **One version per quote.** A version becomes active only after both replicas have compiled it. New quotes are stamped with the active version; replay and redeem use the version saved on the quote.

## 2. Components

```
      harness/  (data generator · catalog mock · k6 load · chaos scripts · invariant checker)
          │ HTTP
   ┌──────▼──────┐  POST /rules/publish → prepare(v) on both replicas → activate v
   │   gateway   │  stamps X-Rule-Version on new quotes; routes only to /ready replicas;
   └──┬───────┬──┘  retries a quote on the other replica if one is down
 ┌────▼───┐ ┌─▼──────┐  in memory: every CompiledRuleSet (immutable), customer facts
 │pricing1│ │pricing2│  /ready only after all versions are loaded and LISTEN is up
 └────┬───┘ └─┬──────┘
      └───┬───┘  quote insert · redeem transaction · LISTEN facts_changed
   ┌──────▼──────┐
   │ PostgreSQL  │
   └─────────────┘
```

**API:** `POST /quotes` · `GET /quotes/{id}/replay` · `POST /quotes/{id}/redeem` · `POST /orders/{id}/refunds` · `POST /rules/publish`

## 3. Data model

```
rule_versions     (version PK, rules JSONB, checksum, status prepared|active|retired, created_at)
active_version    (singleton: version)
quotes            (id PK, version, evaluated_at, customer_id, branch_id, channel, cart JSONB,
                   facts JSONB, subtotal, discount, total, trace JSONB, trace_hash, engine_build, expires_at)
quote_allocations (quote_id, line_no, unit_no, rule_id, amount)   PK(quote_id, line_no, unit_no, rule_id)
orders            (id PK, quote_id UNIQUE, idempotency_key UNIQUE, status)
redemptions       (customer_id, rule_id, last_redeemed_at, order_id)   PK(customer_id, rule_id)
customer_visits   (customer_id, month, count)                          PK(customer_id, month)
refunds           (id PK, order_id, line_no, unit_nos INT[], amount)
```

Rule versions, quotes and allocations are **write-once**. Redemptions and visits are the only mutable shared state.

## 4. Consistency model

- **Publish (atomic across replicas).**
  1. The gateway stores the version as `prepared`.
  2. Both replicas compile it and return its checksum.
  3. Only when **both** have acknowledged does the gateway set `active_version` and swap its pointer in one atomic store.

  A quote cannot mix versions, even when a publish happens mid-load.
- **Durability.** A quote is inserted, with its allocations, before the response is sent. A quote ID the client has received can always be replayed.
- **Replay** re-prices the stored cart under the stored version, `evaluated_at` and facts snapshot, never live state. It compares totals and `trace_hash`.
- **Quote = optimistic read.** In-memory facts may be a moment stale; redeem is the authority.
- **Redeem = one transaction** on the quote's saved version:
  ```sql
  INSERT INTO redemptions VALUES ($cust, $rule, $now, $order)
  ON CONFLICT (customer_id, rule_id) DO UPDATE SET last_redeemed_at = $now, order_id = $order
    WHERE redemptions.last_redeemed_at <= $now - interval '720 hours'   -- fixed elapsed time
  RETURNING order_id;            -- no row ⇒ claim lost
  ```
  - The same statement covers a customer's first-ever claim, where `SELECT … FOR UPDATE` would lock nothing.
  - The same transaction increments the visit count and checks Nth-visit eligibility, then runs `NOTIFY facts_changed`. Postgres delivers the notification only when the transaction commits.
  - **Any claim lost ⇒ the whole transaction rolls back.** No order, claim or visit is written. The response is **409** with a revised quote that omits the offer; its trace shows `limit_used` with the winning order, branch and time.
  - The customer accepts by redeeming the revised quote, which re-checks every claim and Nth-visit condition from scratch.
- **Abandoned order:** nothing was claimed, and the quote expires (15-minute TTL). A full cancel releases the claim if it still belongs to that order; a partial refund keeps it.

## 5. Failure modes and chaos tests

Every row is exercised by a script in `harness/`, with the invariant checker running throughout.

| Failure (injected) | Handling | Invariant checked |
|---|---|---|
| Replica killed mid-load | The gateway stops routing to it and retries the quote on the other replica | load report: achieved rps, failures, p95 |
| Replica killed during `prepare` | Publish aborts; the version stays `prepared`; the old version stays active | no quote stamped with an unactivated version |
| Replica restarts | Loads all versions and facts, then reports `/ready`; receives no traffic until then | replay matches |
| Redeem response lost, client retries | Idempotency key returns the original result | exactly one persisted claim |
| 200 concurrent redeems (distinct quotes + keys, same customer and offer), 2 replicas | The row conflict serializes them: one commits, 199 roll back with 409 | 1 claim row, 1 success, 0 orders without a claim |
| Postgres restarted during the race | Transactions abort; clients retry with the same key | exactly one persisted claim |
| `LISTEN` connection dropped | Replica leaves `/ready`, reloads facts, rejoins | limits hold (enforced at redeem) |
| Postgres down | Quotes return 503 (no unstored quote); redeem writes nothing | no partial order |
| Search hits the node budget | Explicit 503 `search_budget_exceeded`, counted as a failure in the load report | 0 on golden and load carts |
| Σ unit allocations ≠ discount, or allocation > unit net | Quote rejected (500) and logged | checked on every quote |

**Live invariants:** one claim per (customer, rule) per 720 hours; allocations sum exactly and never exceed a unit's price; one version per quote; replay matches; 1,000 identical runs give an identical trace.

## 6. Deliberately left out

- **Multi-tenancy.** The brief is one chain; each retailer would get its own deployment. Extension: add `tenant_id` to versions, quotes and redemptions, with one active pointer per tenant.
- **New rule *types* at runtime.** Rule *data* is published live; a new type needs code.
- Tax, shipping, multiple currencies, loyalty points, authentication, an authoring UI and a catalog service (prices come from the harness mock and are frozen into the quote).
- **High availability for the gateway.** It is a single point of failure; production would keep the active pointer in Postgres and fail over.
- **Memory.** All versions and all customer facts are held in memory, which is fine at demo scale. Production would page out old versions and cache facts in an LRU.
- **Level 3 draft simulation.** We do property-based allocation tests instead.
- **Search shortcuts** (decomposition, memoization, removing rules another rule always beats, LP bounds), a quote cache and an asynchronous quote insert. These are added only if profiling shows the need, and only with the brute-force check passing.

**Residual risk:** the search is exponential in the worst case. The node budget turns that into a counted, explicit failure instead of a wrong price or a timeout. We measure that real carts never reach it.
