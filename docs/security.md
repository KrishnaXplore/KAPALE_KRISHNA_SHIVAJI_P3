# Security and trust

Companion to [DESIGN.md](../DESIGN.md). Threat focus: getting a lower price than allowed, bypassing customer limits, publishing or changing promotions without authority, and refunding money that was not paid.

## 1. Trust boundaries

| Caller | Authenticates with | Trusted for |
|---|---|---|
| App backend, till service (data plane) | service credential: bearer `p3s_<kid>_<secret>` (mTLS in production is a documented gap). Its `service:` scope is the identity `svc:<service>`, stable across rotation; the credential ID only authenticates (logged and audited) | channel, branch (scopes bind them), cart SKUs and quantities |
| Customer | identity-provider session token (JWT, verified signature and expiry), forwarded by the app or till | **customer ID** — never taken from the request body |
| Marketing users (control plane) | SSO user token with roles | drafts, simulation, publish (by role) |
| Replicas | reachable only on the internal network; accept only requests carrying the gateway's `P3-Signature` (HMAC-SHA256 over method, path, raw query, body SHA-256, every `P3-*` header sorted, and `ts`; \|now − ts\| ≤ 30 s; constant-time compare; checked before the body is decoded, else `401 bad_signature`). The principal travels in the signed `P3-Principal` header | nothing from clients directly; roles are re-checked from the signed principal |

## 2. Trusted prices

Clients send **SKU and quantity only**. Unit prices come from the **catalog version** pinned at admission (per branch), published and versioned exactly like rule sets. A quote records both `rule_version` and `catalog_version`; replay uses both. A client-supplied price is rejected (`400 price_not_accepted`). For channels that must price items outside the catalog (open-price items), the till service signs the priced line (HMAC with a per-branch key); unsigned open prices are rejected.

## 3. Customer identity

- The customer ID on a quote is the subject (`sub`) of the verified customer token (`X-Customer-Token`): `alg` EdDSA only (never `none`, never HMAC), signature by the JWKS key named by `kid` (JWKS file or URL cached ≤ 10 min), `iss`, `aud`, `exp` and `nbf` checked with 60 s clock skew. A body that names `customer_id` is `400 invalid_request`.
- A quote for customer A cannot be redeemed by a session for customer B, nor a customer quote anonymously, nor an anonymous quote by a customer session (`403 customer_mismatch`).
- Anonymous carts are allowed; rules with `customer_limit` or customer eligibility are then rejected with `customer_required`.
- Loyalty cards at the till are exchanged for a customer token by the till service; raw card numbers never reach the engine.

## 4. Roles and permissions

| Role | Permissions |
|---|---|
| `marketing.editor` | create/edit drafts, validate, simulate |
| `marketing.publisher` | publish a draft that has a passing simulation of its exact checksum; four-eyes (on unless `P3_FOUR_EYES=false`): the publisher must not be **any** editor of the draft (every `POST`/`PUT` author is recorded) |
| `marketing.emergency` | revoke a promotion immediately |
| `checkout.service` | quote and redeem for its own channel and branch (scopes `branch:`, `channel:`); replay and redeem only its own caller scope's quotes; refund orders it redeemed |
| `refund.branch` | refund orders of its branch |
| `refund.any` | refund any order (support) |
| `admin` | issue, rotate and revoke service credentials; read the audit log; replay any quote |

The gateway enforces the matrix per endpoint (docs/openapi.yaml; `internal/gateway` `policies`); replicas re-check every role and binding from the signed principal, so a gateway bug cannot widen access. Refund ownership (own order, own branch via the order's quote, `refund.any`) is decided by `checkout` from the stored order under its lock, never from the request. `/internal/*` routes are replica-only (`system:gateway`) and have no public route.

Every control-plane write (draft save, simulation, publish, revoke, credential issue and revoke) appends `audit_log` with the principal, time and checksum in the same transaction; a repeated revoke is a no-op and adds no row.

## 5. Promotion ID lifecycle

- `id` is permanent. Editing a promotion keeps its ID across versions; its `limit_key` cannot change (DB trigger on `promotion_ids`).
- Removing a promotion retires its ID; a retired ID **cannot be reused**, not even for the same promotion (publish rejects it; `promotion_ids` keeps `retired_at` set). Bringing a promotion back means a new ID, and with it a new `limit_key` unless the old one is deliberately shared.
- Several promotions may share one `limit_key` deliberately (a "family" with one shared limit). Creating a new ID with a new `limit_key` to give customers a fresh allowance is a business decision recorded in the audit log, not a loophole.

## 6. Emergency revocation

`POST /control/revocations/{rule_id}` inserts into `revocations` under the revocation lock ([database.md §2](database.md)); quote admission reads the revoked set, so the rule stops applying to new quotes at once. Editors then remove the rule in the next draft (a new version). Pinned quotes that applied the rule are **repriced at checkout without it** (`409`, reason `revoked`); replay still reproduces the original quote, because replay explains history.

## 7. Abuse and resource limits

- Request size ≤ 256 KiB; cart limits in [ALGORITHM.md §4](ALGORITHM.md#limits-explicit-never-a-silently-worse-price); rule-set limits enforced at publish.
- Per-principal rate limits at the gateway (token bucket per principal, in memory, sharded locks; defaults 200 req/s burst 400 for services, 20 req/s burst 40 for users): `429 rate_limited` with `Retry-After` at once, without slowing other principals. Quote concurrency is bounded by the replica worker pool (`GOMAXPROCS`), so overload returns `503 retry_later` at once instead of queueing past the latency budget. Simulations run one at a time on their own pool (`GOMAXPROCS/4`) behind a bounded queue (`429` when full).
- Strict decoding: JSON only, unknown fields (with the JSON path), duplicate keys, trailing data and nesting deeper than 32 are `400`; a `price`, `unit_price` or `amount` on a line is `400 price_not_accepted` before any other check; malformed quote, order and draft IDs are `404` before any lookup. Error messages never carry SQL, stack traces or secrets.
- Secrets (DB password, HMAC keys, token-verification keys) from environment/secret files, never in the repo; lifecycle in §8.
- TLS between services in production (documented gap: the Compose demo uses plain HTTP on a private Docker network, and `p3 token` is a demo-only local EdDSA issuer).
- Graceful shutdown: on SIGTERM a server sets `draining` so `/readyz` returns `503 not_ready` at once, waits ≥ 2 s (two gateway `/readyz` probe intervals) so the gateway stops routing to it, drains in-flight requests via `http.Server.Shutdown` (≤ 10 s), stops the facts listener, credential listener and pollers, and closes pools. The gateway stops routing to a replica that fails its `/readyz` probe (every 1 s) or a connection, retrying quotes once on another replica with the same stamp.

## 8. Credential lifecycle

| Credential | Issue | Rotate | Revoke |
|---|---|---|---|
| Service tokens (app, till, support tools) | `admin` creates (`POST /control/credentials`) with scopes and an expiry ≤ 90 days; the secret is shown once and stored only as a SHA-256 hash (`credentials` table). The first admin credential is bootstrapped with `p3 credentials issue --service … --scope role:admin` (audited as `system:cli`) | `POST /control/credentials/{kid}/rotate` issues a new token for the same service and scopes; both work during the overlap; the identity (`svc:<service>`) is unchanged, so quotes, orders and idempotent operations made with the old token still belong to the caller | `DELETE /control/credentials/{kid}`: `revoked_at` set; the gateway caches credentials in memory, refreshed by `NOTIFY credentials_changed` and a 30 s poll, so a revoked token stops working within 30 s (measured: within tens of ms via NOTIFY) |
| Gateway → replica HMAC key | generated at deploy (`P3_HMAC_KEY=kid:hex`, the gateway's signing key) | replicas accept a set (`P3_HMAC_KEYS=kid:hex,kid:hex`): add the new `kid` to replicas, switch the gateway, then drop the old | remove the `kid` from `P3_HMAC_KEYS`; replicas reject it on restart |
| Till open-price signing keys (per branch) | issued per branch with `kid` | same overlap rotation | revocation invalidates new signatures; already-stored quotes stay valid (their prices are recorded) |
| Customer-token verification keys | identity provider's JWKS, cached with TTL ≤ 10 min | follows the provider's `kid` | provider removes the key; cache expiry bounds staleness |
| Marketing user access | SSO JWT (EdDSA, `roles` claim; same checks as customer tokens); roles granted in the identity provider | — | role removal takes effect on the next token (roles read per request from the token claims; no role cache) |
| Development tokens | `p3 token keygen` writes an Ed25519 key and its JWKS; `p3 token --kind sso\|customer --sub … [--roles …]` mints JWTs. Trusted only where that JWKS is configured; demo-only | new keygen | drop the JWKS |

Every issue, rotation and revocation is written to `audit_log`.
