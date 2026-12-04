# ADR 0003: A version-stamping gateway, not a plain load balancer; the pointer swap is the linearization point

Status: accepted (phase 0)

## Context
Publishing must be atomic across replicas and no quote may mix versions. Nginx can balance load but cannot stamp versions or run prepare/activate.

## Decision
A Go gateway stamps every admitted quote with (rule version, catalog version, evaluation time) and runs prepare → durable activate → pointer swap. The gateway pointer swap is the single moment publication takes effect; the durable pointer is the recovery state. No pause of quote admission is needed because quotes are pinned.

## Consequences
Single gateway is a SPOF in the demo (ADR 0005). Replicas must accept only gateway-signed requests.
