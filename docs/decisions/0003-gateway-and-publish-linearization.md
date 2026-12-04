# ADR 0003: A version-stamping gateway, not a plain load balancer; the pointer swap is the linearization point

Status: accepted (phase 0)

## Context
Publishing must be atomic across replicas and no quote may mix versions. Nginx can balance load but cannot stamp versions or run prepare/activate.

## Alternatives considered
- **Nginx/HAProxy load balancer + replicas polling the DB for the active version**: simple, but replicas switch at different moments, so two quotes in the same second can use different versions and "atomic across replicas" fails.
- **Pause quote admission during activation**: gives a clean cut, but every publish adds a latency spike; unnecessary because quotes are pinned at admission.
- **Consensus (Raft/etcd) for the active pointer**: removes the gateway SPOF for publishing, but adds a cluster to run; deferred (ADR 0005).

## Decision
A Go gateway stamps every admitted quote with (rule version, catalog version, evaluation time) and runs prepare → durable activate → pointer swap. The gateway pointer swap is the single moment publication takes effect; the durable pointer is the recovery state. No pause of quote admission is needed because quotes are pinned.

## Consequences
Single gateway is a SPOF in the demo (ADR 0005). Replicas must accept only gateway-signed requests.
