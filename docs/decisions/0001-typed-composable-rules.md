# ADR 0001: Promotions are a typed composable language, not code or fixed types

Status: accepted (phase 0)

## Context
Marketing must create new promotions without releases. Six fixed types (the prototype) need a release for every new idea; arbitrary scripting makes the best price unprovable and replay unsafe.

## Alternatives considered
- **Six fixed rule types** (prototype): simple and fast, but every new promotion needs a release — fails the "no engineering releases" goal.
- **Embedded scripting (Lua, CEL, JS)**: maximally flexible, but the optimizer cannot know which units a rule consumes or bound its saving, so the best price becomes unprovable and replay depends on script runtimes.
- **Generic rules engine (Drools-style forward chaining)**: expressive conditions, but no notion of unit consumption or global optimisation; still needs our search on top.

## Decision
Rules are composed from eligibility, pattern slots, benefits, stage-3 requirements and policy (docs/ALGORITHM.md §1). The six Aptos types are templates. Every condition is classified into stage 1, 2 or 3 at publish; anything else is rejected. Publish-time complexity limits bound search cost.

## Consequences
New promotions (tiers, spend-X-get-Y, combos) need no code. The optimizer sees one generic mechanism, so the oracle covers every combination. Some exotic conditions (depending on another promotion's outcome) are deliberately not expressible.
