# P3 · Promotion and Pricing Engine — Design

Go · PostgreSQL 16 · Docker Compose (1 gateway + 2 pricing replicas) · k6. Money is int64 minor units (cents).
This document is the design submission. Search, rule semantics, trace, allocation and alternatives are in **Appendix A**: [`docs/ALGORITHM.md`](docs/ALGORITHM.md).

## 1. The hard core

1. **Exact best price within 50 ms.** Stacking is weighted set packing with conflicts, and greedy is wrong ($40 vs $34). We run one exact branch-and-bound search over compiled rules. Its first answer to beat is the greedy price, and its bound never underestimates the remaining savings. Ties are never pruned, so the stated tie order holds. If the search cannot prove the optimum within 200k nodes or 35 ms, the quote **fails explicitly**; it never returns a non-optimal price. The 35 ms is a *guard* on one search; the 50 ms end-to-end p95 is a *measured target*.
2. **Pricing never blocks on the database.** The *calculation* reads only in-memory inputs: all versions are compiled before a replica takes traffic, and customer facts are refreshed through `LISTEN/NOTIFY`. The *response* then waits for the quote's PostgreSQL insert to commit, and the p95 we report includes it.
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
refund_units      (order_id, line_no, unit_no, refund_id, amount)    PK(order_id, line_no, unit_no)
```

Rule versions, quotes and allocations are **write-once**. Redemptions and visits are the only mutable shared state.

## 4. Consistency model

- **Publish (atomic across replicas).**
  1. The gateway validates the rules and stores the version as `prepared`.
  2. Both replicas compile it and return its checksum.
  3. Only when **both** have acknowledged does the gateway set `active_version` and swap its pointer in one atomic store.

  A quote cannot mix versions, even when a publish happens mid-load.
- **Durability.** A quote and its allocations are committed before the response is sent, so a quote ID the client has received can always be replayed.
- **Replay** re-prices the stored cart under the stored version, `evaluated_at` and facts snapshot, never live state. It compares totals and `trace_hash`. Replay has **no 35 ms guard**: it uses the same 200k node budget, which the original search passed and which gives the same result, plus a separate 2 s deadline. So a quote that was accepted once can always be reproduced, even under load.
- **Quote = optimistic read.** In-memory facts may be a moment stale; redeem is the authority.
- **Redeem = one transaction** on the quote's saved version. Locks are always taken in the same order, **visits row first, then redemption rows in `rule_id` order**, so two redeems for the same customer cannot deadlock:
  ```sql
  INSERT INTO customer_visits VALUES ($cust, $month, 1)                 -- 1. always first
  ON CONFLICT (customer_id, month) DO UPDATE SET count = customer_visits.count + 1
  RETURNING count;            -- nth_visit rule applied and count ≠ N ⇒ claim lost
  INSERT INTO redemptions VALUES ($cust, $rule, $now, $order)          -- 2. per limited rule, by rule_id
  ON CONFLICT (customer_id, rule_id) DO UPDATE SET last_redeemed_at = $now, order_id = $order
    WHERE redemptions.last_redeemed_at <= $now - interval '720 hours'
  RETURNING order_id;         -- no row ⇒ claim lost (also correct for a first-ever claim)
  ```
  Then insert the order and run `NOTIFY facts_changed, '<customer_id>'`. Postgres delivers it only on commit. The payload is a **refresh signal, not data**.
  - **Any claim lost ⇒ the whole transaction rolls back**; no order, claim or visit is written. **Then a second transaction stores a revised quote**, so the client can redeem or replay it. Its inputs are the original quote's **version**, **fresh facts read from Postgres** (so they include the winning claim) and a **new `evaluated_at`**. The trace shows `limit_used` (winning order, branch and time), or `outside_window` if the new time ended a promotion. The response is **409** with that quote. Redeeming it re-checks everything.
- **Abandoned order:** nothing was claimed. After 15 minutes the quote can no longer be **redeemed**, but it stays stored and **replayable forever**. A full cancel releases the claim (if it still belongs to that order) and decrements that month's visit count. Orders already placed are not repriced. A partial refund keeps both.

## 5. Failure modes and chaos tests

Every row is exercised by a script in `harness/`, with the invariant checker running throughout.

| Failure (injected) | Handling | Invariant checked |
|---|---|---|
| Replica killed mid-load | The gateway stops routing to it and retries the quote on the other replica | load report: achieved rps, failures, p95 |
| Replica killed during `prepare` | Publish aborts; the version stays `prepared`; the old version stays active | no quote stamped with an unactivated version |
| Replica restarts | Starts `LISTEN` **first**, then loads all versions and the facts snapshot, then reports `/ready`. Each notification, queued or new, makes one listener goroutine **re-read that customer's facts** from Postgres, one at a time and in order. A re-read always returns current committed state, so the cache never moves backward (snapshot says 6 visits, an old event can't set it to 5) | no missed commit; facts never regress |
| `LISTEN` connection dropped | Replica leaves `/ready` and repeats the same steps: `LISTEN`, snapshot, apply queue | limits hold (enforced at redeem) |
| Redeem response lost, client retries | Idempotency key returns the original result | exactly one persisted claim |
| Postgres restarted during the race | Transactions abort; clients retry with the same key | exactly one persisted claim |
| 200 concurrent redeems, distinct quotes and keys | The row conflict serializes them: one commits, 199 roll back with 409 | 1 committed order with the offer (= the claim row); 199 × 409, each with a stored revised quote; no orders, claims or visits for the 199 |
| Two redeems for one customer sharing two limited rules | Fixed lock order: visits row, then rules by id | no deadlock; one wins |
| Postgres down | Quotes return 503 (no unstored quote); redeem writes nothing | no partial order |
| Search hits 200k nodes or the 35 ms guard | Explicit 503 `search_budget_exceeded`, counted in the load report | 0 on golden and load carts; p95 < 50 ms is reported separately |
| Allocation sum ≠ discount, or allocation > unit price | Quote rejected (500) and logged | checked on every quote |

**Live invariants:** one claim per (customer, rule) per 720 hours; allocations sum exactly and never exceed a unit's price; one version per quote; replay matches; 1,000 identical runs give an identical trace.

## 6. Deliberately left out

- **Multi-tenancy.** The brief is one chain; each retailer would get its own deployment. Extension: add `tenant_id` to versions, quotes and redemptions, with one active pointer per tenant.
- **New rule *types* at runtime.** Rule *data* is published live; a new type needs code.
- **Out of domain:** tax, shipping, multiple currencies, loyalty points, authentication, an authoring UI and a catalog service. Prices come from the harness mock and are frozen into the quote.
- **High availability for the gateway.** It is a single point of failure; production would keep the active pointer in Postgres and fail over.
- **Memory.** All versions and all customer facts are held in memory, which is fine at demo scale. Production would page out old versions and cache facts in an LRU.
- **Level 3 draft simulation.** We do property-based allocation tests instead.
- **Search shortcuts** (decomposition, memoization, removing rules another rule always beats, LP bounds), a quote cache and an asynchronous quote insert. These are added only if profiling shows the need, and only with the brute-force check passing.

**Residual risk:** the search is exponential in the worst case. The node and time budget turns that into a counted, explicit failure, never a wrong price; we measure that real carts never reach it. The panel may prefer a flagged greedy price; we don't, because a silent over-charge is the till-vs-app bug the brief describes.
