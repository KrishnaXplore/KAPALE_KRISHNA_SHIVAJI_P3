# ADR 0007: A visit is one committed order

Status: accepted (phase 0)

## Context
Nth-visit promotions need a precise definition; a restaurant visit and an order differ.

## Alternatives considered
- **Visit = distinct day with an order**: closer to "visit" for dine-in, but two genuine visits on one day count once and the till must know the day boundary per timezone.
- **Visit = check-in event**: most accurate, but needs a separate check-in feed the chain does not have.

## Decision
A visit is one committed, non-cancelled order by the customer at any branch or channel, counted per business-calendar month in the configured timezone (default UTC). Incremented in the checkout transaction.

## Consequences
Two orders in one sitting count twice; documented for marketing. A different definition would be a new eligibility primitive.
