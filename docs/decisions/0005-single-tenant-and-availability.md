# ADR 0005: Single tenant; single gateway and single Postgres primary accepted for this deployment

Status: accepted (phase 0)

## Context
The brief is one 50-branch chain. Multi-tenancy and HA add large scope.

## Alternatives considered
- **Multi-tenant from day one**: needed for a SaaS platform, not for one chain; adds tenant isolation to every table, cache and limit.
- **Two active gateways now**: removes the SPOF, but needs a lease protocol for publish coordination; deferred with a documented path.
- **Managed Postgres with automatic failover**: production choice; outside a local Compose demo.

## Decision
One tenant, one currency. Gateway and Postgres primary are single points of failure, documented. Production path: two gateways with a Postgres advisory-lock lease for publish coordination; Postgres streaming replica with automated failover; replicas already stateless.

## Consequences
Outage of gateway or primary stops quoting/checkout in the demo. Recorded as a known limit in README.
