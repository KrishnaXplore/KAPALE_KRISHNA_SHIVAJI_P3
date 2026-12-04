# ADR 0006: Prices come from a versioned catalog, never from the client

Status: accepted (phase 0)

## Context
A client-supplied price lets anyone lower their bill.

## Decision
Clients send SKU and quantity. Prices come from an immutable catalog version per branch, pinned per quote and replayed with it. Open-price items require a till-signed line.

## Consequences
Catalog publishing reuses the rule publish protocol. Quotes record catalog_version.
