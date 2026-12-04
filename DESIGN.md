# P3 · Promotion and Pricing Engine — Design

One restaurant chain with 50 branches and online ordering. Go · PostgreSQL 16 · Docker Compose (1 gateway + 2 pricing replicas) · k6. Money is int64 minor units. Marketing publishes JSON offers at runtime. The app and the till get the same price for the same cart, rule version and customer facts.
Details (rule semantics, search, SQL, full chaos matrix, alternatives, verification): **Appendix A**, [`docs/ALGORITHM.md`](docs/ALGORITHM.md).

## 1. The hard core

1. **Exact best price within 50 ms.** Stacking is weighted set packing with conflicts, and greedy is wrong ($40 vs $34). We run one exact branch-and-bound search with a greedy starting price. Its bound covers all remaining savings, and it keeps branches that can still win an equal-price tie. If it can't prove the optimum within its guards (200k nodes, 35 ms), it returns an explicit error, never a guessed price.
2. **Pricing never blocks on the database.** The calculation reads only in-memory inputs: compiled rule versions and customer facts. A successful response then waits for its quote and allocations to commit, and the reported p95 includes that write.
3. **Claim at checkout, not at quote.** Quoting changes no redemption state. Checkout claims the 720-hour offer in one transaction. An abandoned quote consumes nothing.
4. **No lost cent.** Each rule's actual saving is stored per unit. Order discounts are split against each line's remaining balance (largest remainder, ties to the last line). Refunds read the stored amounts.
5. **One version per quote.** The gateway activates a version only after both replicas have compiled it. Replay and checkout use the version saved on the quote.

## 2. Components

```
 app · till · harness                     marketing
        │   POST /quotes, /redeem, /refunds    │  POST /rules/publish
        └───────────────┬──────────────────────┘
                 ┌──────▼──────┐  version authority: serializes publishes, stamps
                 │   gateway   │  version + evaluated_at on each new quote, routes
                 └──┬───────┬──┘  only to /ready replicas, retries on the other one
          ┌─────────▼┐     ┌▼─────────┐  in memory: compiled rule versions,
          │ replica A│     │ replica B│  customer facts (refreshed on NOTIFY)
          └─────────┬┘     └┬─────────┘
                    └───┬───┘  quote + allocations · checkout tx · LISTEN
              ┌─────────▼─────────┐
              │   PostgreSQL 16   │  versions, quotes, orders, claims, visits, refunds
              └───────────────────┘
```

**API:** `POST /quotes` · `GET /quotes/{id}/replay` · `POST /quotes/{id}/redeem` · `POST /orders/{id}/refunds` · `POST /rules/publish`

## 3. Data model

| Record | Key and purpose |
|---|---|
| `rule_versions`, `active_version` | Immutable rule JSON and checksum per version; `prepared` / `active` / `retired`. A singleton row holds the active version. Versions used by quotes are never deleted. |
| `quotes`, `quote_allocations` | Version, engine build, priced cart, `evaluated_at`, facts snapshot, totals, stable trace and its hash, redemption expiry. Allocations keyed by (quote, line, unit, rule). Write-once. |
| `orders` | Accepted quote (`UNIQUE`), final total, idempotency key + request fingerprint. A quote can be committed once. |
| `customer_visits`, `redemptions` | Completed-order count per (customer, business month). Last claim per (customer, stable promotion ID), so editing an offer's terms doesn't reset history. |
| `refunds`, `refund_units` | Refund request (key + fingerprint) and result. `PK(order, line, unit)` stops a unit being refunded twice. |

## 4. Consistency model

**Publish.** The gateway handles one publish at a time:
1. It validates the rules and stores the version as `prepared`.
2. Both replicas compile it and confirm its checksum.
3. Only then does the gateway commit `active_version` and switch its pointer. That switch is the cutover for new quotes.

In-flight requests keep their stamp. A failed prepare leaves the old version active. On restart the gateway reads `active_version` and waits for ready replicas.

**Quote and replay.** A quote pins version, cart, branch, channel, `evaluated_at` and customer facts. A retry on the other replica keeps the same version and time. If a write succeeded but its response was lost, an extra quote may remain; that's harmless, because quoting claims nothing. Replay re-prices the saved inputs and compares total and trace hash. It has no 35 ms guard, only the deterministic node budget and a 2 s deadline. The 15-minute expiry stops *checkout*, not replay.

**Checkout (redeem).** One transaction on the quote's version:
1. Lock the customer's visits row for the business month first, then claim rows in promotion-ID order. The fixed order prevents deadlocks.
2. Re-price with the authoritative facts.
3. Check the Nth visit and conditionally claim each limited offer (`last_redeemed_at ≤ now − 720 h`).
4. Insert the order and increment the visit count. Everything commits together, along with `NOTIFY`.

If the decision changes or a claim is unavailable, roll back, store a revised quote built from fresh facts, and return 409 with it. Accepting the revised quote re-checks everything. A retry with the same key and fingerprint returns the saved outcome. SQL is in Appendix A §6.

**Customer facts.** Each replica starts `LISTEN` *before* loading its snapshot. A notification only names a customer; one background goroutine re-reads that customer's facts in order, so the cache never moves backward. A replica whose `LISTEN` connection drops leaves `/ready` until it has reloaded. Quote facts may be slightly stale, which is why checkout re-validates.

**Refund.** The refunded amount is unit price minus that unit's stored allocations. All refund units are written in one transaction. An overlapping request can't refund a unit twice, and a retry returns the stored result.

## 5. Failure handling

Each row is injected by a script in `harness/` while the invariant checker runs. The full matrix is in Appendix A §7.

| Failure | Handling | Invariant |
|---|---|---|
| Replica down, or doesn't have the version | Gateway routes to the other ready replica; a recovering replica warms up before `/ready` | one version per quote |
| Replica dies during `prepare` | Publish aborts; old version stays active | no unactivated stamp |
| 200 concurrent checkouts, distinct quotes and keys, same customer and offer | Serialized by row locks: 1 commits; 199 roll back, each 409 with a stored revised quote | 1 promoted order; no order, claim or visit from the 199 |
| Lost response, client retry, Postgres restart mid-transaction | Rollback; key + fingerprint returns the saved outcome | exactly one claim |
| `LISTEN` dropped | Leave `/ready`, re-subscribe, reload | facts never regress |
| Search guard hit, or quote write fails | Explicit error (503), counted in the load report | no unproven or unstored quote |
| Allocation sum ≠ discount, or > unit price | Quote rejected and logged | checked on every quote |

## 6. Trade-offs and what was left out

- **Choices:** a single gateway coordinates activation (no failover); the quote path waits for PostgreSQL durability; all versions and test customer facts are held in memory. 35 ms and 200k nodes are *guards*; **p95 < 50 ms at 200 rps** is a separate *measured* target, and if it's missed we report the profile and the fix.
- **Out of scope:** multi-tenancy (one deployment per retailer), new rule *types* at runtime, tax, shipping, multiple currencies, authentication, an authoring UI, restoring an offer or visit on cancel, gateway HA, and Level 3 draft simulation (we do property-based allocation tests). Search shortcuts (decomposition, memoization, dominance) wait until they are shown to preserve exact pricing and tie semantics.
- **Residual risk:** dense, overlapping offers can still exhaust the search guard. That is an explicit, counted error, never a wrong price, and the benchmark establishes how often it happens.
