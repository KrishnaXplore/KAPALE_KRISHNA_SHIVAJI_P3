# Security and trust

Companion to [DESIGN.md](../DESIGN.md). Threat focus: getting a lower price than allowed, bypassing customer limits, publishing or changing promotions without authority, and refunding money that was not paid.

## 1. Trust boundaries

| Caller | Authenticates with | Trusted for |
|---|---|---|
| App backend, till service (data plane) | service credential (mTLS in production; bearer token signed by the platform in the demo) | channel, branch, cart SKUs and quantities |
| Customer | identity-provider session token (JWT, verified signature and expiry), forwarded by the app or till | **customer ID** — never taken from the request body |
| Marketing users (control plane) | SSO user token with roles | drafts, simulation, publish (by role) |
| Replicas | reachable only on the internal network; accept only requests carrying the gateway's HMAC header | nothing from clients directly |

## 2. Trusted prices

Clients send **SKU and quantity only**. Unit prices come from the **catalog version** pinned at admission (per branch), published and versioned exactly like rule sets. A quote records both `rule_version` and `catalog_version`; replay uses both. A client-supplied price is rejected (`400 price_not_accepted`). For channels that must price items outside the catalog (open-price items), the till service signs the priced line (HMAC with a per-branch key); unsigned open prices are rejected.

## 3. Customer identity

- The customer ID on a quote is the subject of the verified customer token. A quote for customer A cannot be redeemed by a session for customer B (`403`).
- Anonymous carts are allowed; rules with `customer_limit` or customer eligibility are then rejected with `customer_required`.
- Loyalty cards at the till are exchanged for a customer token by the till service; raw card numbers never reach the engine.

## 4. Roles and permissions

| Role | Permissions |
|---|---|
| `marketing.editor` | create/edit drafts, validate, simulate |
| `marketing.publisher` | publish a validated, simulated draft (cannot publish own draft without a second approver: 4-eyes, configurable) |
| `marketing.emergency` | revoke a promotion immediately |
| `checkout.service` | quote, redeem for its own channel and branch |
| `refund.branch` | refund orders of its branch |
| `refund.any` | refund any order (support) |
| `admin` | manage roles, read audit log |

Every control-plane action is written to `audit_log` with the principal, time and checksum.

## 5. Promotion ID lifecycle

- `id` is permanent. Editing a promotion keeps its ID across versions; its `limit_key` cannot change (DB trigger on `promotion_ids`).
- Removing a promotion retires its ID; a retired ID **cannot be reused** for a different promotion.
- Several promotions may share one `limit_key` deliberately (a "family" with one shared limit). Creating a new ID with a new `limit_key` to give customers a fresh allowance is a business decision recorded in the audit log, not a loophole.

## 6. Emergency revocation

`POST /control/revocations/{rule_id}` inserts into `revocations` and publishes a new version without the rule. Pinned quotes that applied the rule are **repriced at checkout without it** (`409`, reason `revoked`); replay still reproduces the original quote, because replay explains history.

## 7. Abuse and resource limits

- Request size ≤ 256 KiB; cart limits in [ALGORITHM.md §4](ALGORITHM.md#limits-explicit-never-a-silently-worse-price); rule-set limits enforced at publish.
- Per-principal rate limits at the gateway (token bucket, in memory); quote concurrency bounded by the replica worker pool, so overload returns `429`/`503` quickly instead of queueing past the latency budget.
- Secrets (DB password, HMAC keys, token-verification keys) from environment/secret files, never in the repo; rotated by version ID in the key header.
- TLS between services in production; the Compose demo uses a private network and documents this gap.
