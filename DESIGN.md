# P3 Promotion and Pricing Engine — Design

One restaurant chain, 50 branches, one currency. Go, PostgreSQL 16, Docker Compose, and k6. Marketing publishes supported JSON promotions at runtime. The app and till agree for the same priced cart, rule version, and eligibility facts. Branch and channel restrictions can change which offers qualify.

## Architecture and API

```text
App / till / harness          Marketing
          │                      │
          └───────► Gateway ◄────┘
                  version stamp
                    │       │
                Replica A  Replica B
                rules + customer facts in memory
                    │       │
                 PostgreSQL 16
           versions, quotes, orders, claims,
               visits, refunds, retries
```

| Endpoint | Contract |
|---|---|
| `POST /quotes` | Return a quote ID, exact total, version, canonical trace, and line allocations. |
| `GET /quotes/{id}/replay` | Recalculate from the saved inputs and verify the original total and trace. |
| `POST /quotes/{id}/redeem` | Accept a quote or return a 409 with a revised quote and an explanation. |
| `POST /orders/{id}/refunds` | Refund specified quantities using their original paid amounts. |
| `POST /rules/publish` | Validate and activate a complete immutable rule version. |

Both replicas run the same [pricing algorithm](docs/ALGORITHM.md). They read compiled rules and customer snapshots from memory during calculation. A successful quote response waits for a durable audit write, which is included in end-to-end p95. Quoting creates no order, visit, or redemption claim.

## Data model

| Record | Key and purpose |
|---|---|
| `rule_versions`, `active_version` | Immutable JSON, checksum, and version ID. One active pointer. Retain versions referenced by quotes. |
| `quotes` | Write-once ID, rule and pricing semantics versions, search work budget, priced cart, branch, channel, evaluation time, customer facts, totals, trace hash, and redeem-by time. Store the trace and unit allocations with the quote in one write. |
| `customers`, `customer_visits`, `redemptions` | One lockable row per customer. Visits keyed by customer and business-calendar month. Last claim keyed by customer and stable promotion ID, across branches and versions. |
| `orders`, `refunds`, `refund_units` | One order per accepted quote. One refund record per refunded unit, enforced by a unique order, line, and unit key. |
| `operations` | Unique operation scope and idempotency key, request fingerprint, and saved response for redeem and refund. Commit the result with its effects. |

## Consistency and recovery

**Publish.** The gateway serializes publishes. Persist a prepared version and have both replicas compile the same checksum. Commit the active pointer in PostgreSQL and then swap the gateway's admission pointer. Acknowledge publication after the swap. The gateway stamps every admitted quote with one version and evaluation time. In-flight work keeps its stamp, including during rerouting. Each replica checks that it has the stamped version before pricing. On restart or an ambiguous activation commit, resolve the durable pointer before admitting new quotes. An incomplete prepare leaves the old version active.

**Quote and replay.** Pin a single immutable rules object and one customer facts snapshot per quote. Customer facts are provisional. Each replica subscribes to PostgreSQL `LISTEN` before its initial load. A committed checkout notifies a background refresher, which reloads the affected customer from the primary. Refreshes for the same customer are serialized. On listener disconnect, withdraw readiness until resubscribed and reloaded. Replay uses the saved priced cart, time, facts, rules, and matching pricing semantics. Keep the matching evaluator available for retained quotes. Old compiled versions can be loaded from PostgreSQL on the replay path. The 15-minute checkout expiry has no effect on replay.

**Checkout.** Require an idempotency key. In a PostgreSQL `READ COMMITTED` transaction, serialize retries through the operation row. Ensure the customer row exists using `INSERT … ON CONFLICT DO NOTHING`. In a subsequent statement lock that row with `SELECT … FOR UPDATE`, then read visits and claims from the primary. All checkouts for that customer serialize across branches and month boundaries. Check quote expiry and reprice the pinned rule version at the current database time with fresh facts. Compare total, applied promotions, units, and allocations with the accepted quote. If the result changes, save a revised quote and a 409 response without changing visits or claims. Accepting the new quote starts a fresh checkout. Otherwise create the order, record the eligible claims, increment the visit count, and commit the response and notification together. A claim is eligible at exactly 720 elapsed hours; an abandoned quote consumes nothing. A committed retry returns the original response, and a reused key with different input is rejected.

**Refund.** Lock the order, select unrefunded unit IDs in stable order, and refund their stored paid amounts. Commit the refund, unit records, and retry result together. A unique unit key is the database backstop against overlaps.

| Failure to inject in `harness/` | Expected result |
|---|---|
| Kill one replica during a quote or prepare | Rerouted quotes keep their stamp. A failed prepare preserves the active version. |
| Restart the gateway around activation | Recover the durable pointer before admitting requests. A quote uses one version and replay still matches. |
| Drop the facts listener | Withdraw and reload the replica. Checkout still enforces authoritative limits. |
| Send 200 concurrent redeems through both replicas for one customer and offer | One promoted order commits. Losers receive revised prices with the offer rejected and create no orders, claims, or visits. |
| Lose a write response or restart PostgreSQL mid-transaction | An incomplete checkout or refund rolls back. A committed retry returns the stored result. A quote retry may leave an extra audit record. |
| Exhaust the pricing budget or lose quote persistence | Return an explicit error and count it in the load report. Successful quotes are proven and durable. |

## Capacity, trade-offs, and build order

Replicas share no pricing-process state. A single gateway and PostgreSQL primary are availability limits for the demo. Separate concurrent quote work from publish/replay work with bounded worker and connection pools. Keep the active compiled version and in-flight versions in memory. Retain historical rules durably and load them as needed for replay. The customer cache is sized for the harness workload. Track its memory and PostgreSQL connection waits before claiming larger capacity.

Build and verify in this order:

1. **Level 1.** Pure pricing with all rule types, exact search, stable trace, and golden cart tests.
2. **Level 2.** Compose deployment, publish/replay, transactional redemption, failure tests, and a load report at 200 requests/sec with 500 rules and 30-line carts. The target is end-to-end p95 below 50 ms. If it is missed, show the profile and identify the fix.
3. **Level 3.** Property-based money and refund tests. Draft simulation, multi-tenancy, gateway failover, rule-authoring UI, and restoring claims on cancellation are deferred.

Keep the data generator, mocks, k6 script, and invariant checker in `harness/`. `docker compose up` starts the stack. The README records how to run it, measured results, known limits, and what another week would address.
