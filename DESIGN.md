# P3 · Promotion and Pricing Engine — Design

Go · PostgreSQL 16 · Docker Compose (1 gateway + 2 pricing replicas) · k6. Money is int64 minor units (cents).
Search, rule semantics, trace format, allocation and alternatives: [`docs/ALGORITHM.md`](docs/ALGORITHM.md).

## 1. The hard core

1. **Exact best price within 50 ms.** Stacking is weighted set packing with conflicts, and greedy is wrong ($40 vs $34). We use **branch-and-bound** over compiled rules, with the greedy result as the first answer to beat. Its bound never underestimates the remaining savings, so pruning never loses the optimum. Brute force checks small carts.
2. **Pricing never blocks on the database.** Rule versions are compiled into in-memory SKU and category indexes. Customer facts are held in memory and updated through `LISTEN/NOTIFY`.
3. **Claim timing.** Quoting is read-only. The once-per-30-days claim is made **at redeem** with one atomic SQL statement. An abandoned order never claimed anything.
4. **No lost cent.** Order discounts are split by largest remainder (ties to the last line) and stored per line. Refunds read the stored split.
5. **One version per quote.** The gateway activates a version only after both replicas have compiled it, and stamps that version on every request.

## 2. Components

```
      harness/  (data generator · catalog mock · k6 load · chaos scripts · invariant checker)
          │ HTTP
   ┌──────▼──────┐  POST /rules/publish → prepare(v) on both replicas → activate v
   │   gateway   │  stamps X-Rule-Version; health-checks replicas; retries a quote on
   └──┬───────┬──┘  the other replica if one is down (safe: quoting is read-only)
 ┌────▼───┐ ┌─▼──────┐  in memory, read-only per version: CompiledRuleSet
 │pricing1│ │pricing2│  in memory: customer facts (visits/month, last claim per rule)
 └────┬───┘ └─┬──────┘
      └───┬───┘  quote insert · redeem transaction · LISTEN facts_changed
   ┌──────▼──────┐
   │ PostgreSQL  │
   └─────────────┘
```

**API:** `POST /quotes` · `GET /quotes/{id}/replay` · `POST /quotes/{id}/redeem` · `POST /orders/{id}/refunds` · `POST /rules/publish`

## 3. Data model

```
rule_versions   (version PK, rules JSONB, checksum, status prepared|active|retired, created_at)
active_version  (singleton: version)
quotes          (id PK, version, evaluated_at, customer_id, branch_id, channel, cart JSONB,
                 facts JSONB, subtotal, discount, total, trace JSONB, trace_hash, engine_build, expires_at)
quote_lines     (quote_id, line_no, rule_id, allocated)       PK(quote_id, line_no, rule_id)
orders          (id PK, quote_id, final_quote_id, idempotency_key UNIQUE, outcome, status)
redemptions     (customer_id, rule_id, last_redeemed_at, order_id)   PK(customer_id, rule_id)
customer_visits (customer_id, month, count)                          PK(customer_id, month)
refunds         (id PK, order_id, line_no, qty, amount)
```

Rule versions and quotes are **write-once**. Redemptions and visits are the only mutable shared state.

## 4. Consistency model

- **Publish (atomic across replicas).**
  1. The gateway stores the version as `prepared`.
  2. Both replicas compile it and return its checksum.
  3. Only when **both** have acknowledged does the gateway set `active_version` and swap its pointer in one atomic store.

  The gateway stamps that version on every request, so a quote cannot mix versions, even when a publish happens mid-load.
- **Replay** re-prices the stored cart under the stored version, `evaluated_at` and facts snapshot, never live state, and compares the totals and the `trace_hash`.
- **Quote = optimistic read.** In-memory facts may be a moment stale. That is safe, because redeem is the authority.
- **Redeem = one transaction, serialized per (customer, rule) row:**
  ```sql
  INSERT INTO redemptions VALUES ($cust, $rule, $now, $order)
  ON CONFLICT (customer_id, rule_id) DO UPDATE SET last_redeemed_at = $now, order_id = $order
    WHERE redemptions.last_redeemed_at <= $now - interval '30 days'
  RETURNING order_id;            -- no row ⇒ this request lost the claim
  ```
  - The same statement covers a customer's first-ever claim, where `SELECT … FOR UPDATE` would lock nothing.
  - The visit counter is incremented in the same transaction.
  - **Loser:** it is re-priced under the same version without the offer. The trace shows `limit_used` with the winning order, branch and time. The order commits with `outcome: "repriced"`.
  - After commit, the replica sends `NOTIFY facts_changed`.
- **Abandoned order:** nothing was claimed, and the quote expires (15-minute TTL). A full cancel releases the claim if it still belongs to that order; a partial refund keeps it.

## 5. Failure modes and chaos tests

Every row is exercised by a script in `harness/`, with the invariant checker running throughout.

| Failure (injected) | Handling | Invariant checked |
|---|---|---|
| Replica killed mid-load | Gateway health check removes it and retries the quote on the other replica | p95, no 5xx beyond the retry |
| Replica killed during `prepare` | Publish aborts; the version stays `prepared`; the old version stays active | no quote with an unactivated version |
| Replica restarts and sees an unknown version | Loads the immutable version from Postgres once (`singleflight`) | replay matches |
| Redeem response lost, client retries | Idempotency key returns the original result | exactly one claim |
| Postgres restarted during the redemption race | Transactions abort and clients retry with the same key | exactly one claim |
| `LISTEN` connection dropped | Full reload of the facts store; quotes may be stale meanwhile | limits still hold (enforced at redeem) |
| Postgres down | Quotes return 503 (an unstored quote can't be replayed); redeem has no side effects | no partial order |
| Search exceeds node budget | Best result found so far, `debug.exact=false`, metric | harness asserts never hit on golden/load carts |
| Σ line allocations ≠ discount | Quote rejected (500) and logged | checked on every quote |

**Live invariants:** no double claim, allocations sum exactly, one version per quote, replay matches, 1,000 identical runs give an identical trace.

## 6. Deliberately left out

- **Multi-tenancy.** The brief is one chain. Each retailer would get its own deployment. Extension: add `tenant_id` to versions, quotes and redemptions, with one active pointer per tenant.
- **New rule *types* at runtime.** Rule *data* is published live; a new type needs code.
- Tax, shipping, multiple currencies, loyalty points, authentication, an authoring UI and a catalog service (prices come from the harness mock and are frozen into the quote).
- **High availability for the gateway.** It is a single point of failure; production would keep the active pointer in Postgres and fail over.
- **The facts store holds all customers in memory**, which is fine at demo scale. Production would use an LRU cache with read-through.
- **Level 3 draft simulation.** We do property-based allocation tests instead.
- **Built only if profiling shows the need:** a memo table in the search, removing rules that another rule always beats, a quote-result cache, LP bounds, and a batched quote insert.

**Residual risk:** the search is exponential in the worst case. The node budget turns that risk into a flagged, non-optimal quote instead of a timeout. We measure that real carts never reach it.
