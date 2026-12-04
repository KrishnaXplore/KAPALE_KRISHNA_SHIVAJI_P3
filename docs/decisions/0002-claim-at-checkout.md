# ADR 0002: Customer-limit claims are taken at checkout, not at quote time

Status: accepted (phase 0)

## Context
The brief asks where a once-per-30-days claim is reserved and what happens on abandonment. Reserving at quote time needs expiry jobs and lets an abandoned quote block the customer elsewhere.

## Decision
Quotes are read-only. The claim is written in the checkout transaction under the customer row lock, after repricing with fresh facts (docs/database.md §3). Cancelled orders do not restore claims (out of scope).

## Consequences
Abandoned quotes hold nothing; no reservation state machine. A customer may see an offer in a quote and lose it at checkout (409 with revised price and reason).
