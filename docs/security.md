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
- Removing a promotion retires its ID; a retired ID **cannot be reused**, not even for the same promotion (publish rejects it; `promotion_ids` keeps `retired_at` set). Bringing a promotion back means a new ID, and with it a new `limit_key` unless the old one is deliberately shared.
- Several promotions may share one `limit_key` deliberately (a "family" with one shared limit). Creating a new ID with a new `limit_key` to give customers a fresh allowance is a business decision recorded in the audit log, not a loophole.

## 6. Emergency revocation

`POST /control/revocations/{rule_id}` inserts into `revocations` and publishes a new version without the rule. Pinned quotes that applied the rule are **repriced at checkout without it** (`409`, reason `revoked`); replay still reproduces the original quote, because replay explains history.

## 7. Abuse and resource limits

- Request size ≤ 256 KiB; cart limits in [ALGORITHM.md §4](ALGORITHM.md#limits-explicit-never-a-silently-worse-price); rule-set limits enforced at publish.
- Per-principal rate limits at the gateway (token bucket, in memory); quote concurrency bounded by the replica worker pool, so overload returns `429`/`503` quickly instead of queueing past the latency budget.
- Secrets (DB password, HMAC keys, token-verification keys) from environment/secret files, never in the repo; lifecycle in §8.
- TLS between services in production; the Compose demo uses a private network and documents this gap.
- Graceful shutdown: on SIGTERM the replica turns unready, the gateway stops routing to it, in-flight requests finish (≤ 5 s), then pools close.

## 8. Credential lifecycle

| Credential | Issue | Rotate | Revoke |
|---|---|---|---|
| Service tokens (app, till, support tools) | `admin` creates with scopes and an expiry ≤ 90 days; the secret is shown once and stored only as a SHA-256 hash (`credentials` table) | issue a new token, run both during an overlap window, then revoke the old | `revoked_at` set; gateway caches the revoked set in memory, refreshed by NOTIFY and a 30 s poll, so a revoked token stops working within 30 s |
| Gateway → replica HMAC key | generated at deploy, referenced by `kid` | two keys valid at once; replicas accept both `kid`s during rotation | remove the `kid`; replicas reject it immediately |
| Till open-price signing keys (per branch) | issued per branch with `kid` | same overlap rotation | revocation invalidates new signatures; already-stored quotes stay valid (their prices are recorded) |
| Customer-token verification keys | identity provider's JWKS, cached with TTL ≤ 10 min | follows the provider's `kid` | provider removes the key; cache expiry bounds staleness |
| Marketing user access | SSO; roles granted by `admin` | — | role removal takes effect on the next request (roles read per request from the SSO token claims) |

Every issue, rotation and revocation is written to `audit_log`.
