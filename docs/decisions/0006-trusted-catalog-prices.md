# ADR 0006: Prices come from a versioned catalog, never from the client

Status: accepted (phase 0)

## Context
A client-supplied price lets anyone lower their bill.

## Alternatives considered
- **Trust client prices**: simplest, but any client can lower its bill.
- **Price lookup in the DB per request**: trusted, but puts a DB read on the hot path and breaks replay unless the price is stored anyway.
- **Signed priced carts for every line**: trusted, but each channel must hold signing keys; used only for open-price items.

## Decision
Clients send SKU and quantity. Prices come from an immutable catalog version per branch, pinned per quote and replayed with it. Open-price items require a till-signed line.

## Consequences
Catalog publishing reuses the rule publish protocol. Quotes record catalog_version.
