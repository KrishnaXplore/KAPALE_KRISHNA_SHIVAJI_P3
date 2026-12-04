# Phase 0: System design and contracts

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☑ |
| **Result / commit** | design complete, 12 gaps resolved · `4fe4cf2` |

## Goal and scope
Finalise the architecture before more code. Rewrite `DESIGN.md` and `docs/ALGORITHM.md` for the composable rule model.

## Deliverables
1. **Rule schema v1**: `eligibility` (all/any/not over typed context predicates), `pattern` (slots: selector, qty, role, pick), `benefit` (percent, amount, fixed price, free, tiers, order-level), `requires` (subtotal after items), `policy` (stackable, exclusivity, priority, repeat, customer limit), `availability`. JSON Schema file plus examples expressing all six Aptos rule types.
2. **Condition staging**: every condition classified at publish as stage 1 (context), stage 2 (pattern) or stage 3 (after item discounts). Anything else is rejected.
3. **Domain model and invariants**: unit consumption, stacking, exclusivity, money, determinism, version isolation, claim-once.
4. **Optimization model**: weighted set packing with conflicts, stated mathematically; search order, bound, dominance, decomposition, memoization, tie-break, work budget.
5. **Consistency protocol**: prepare/activate publish, version stamping, replica recovery, replay.
6. **Database schema** and redemption lifecycle (claim at checkout; abandoned quote holds nothing).
7. **API contracts**: data plane (quote, replay, redeem, refund) and control plane (draft, validate, simulate, publish, list versions), errors.
8. **Test strategy**: oracle, golden carts, property tests, fuzzing, concurrency, chaos, load.
9. **ADRs** in `docs/decisions/` for every non-obvious choice (typed DSL not code, claim-at-checkout, gateway not Nginx, exact search not heuristics).

## Correctness acceptance
- Every Aptos requirement maps to a schema feature and a test (traceability table).
- Every invariant names the mechanism that enforces it and the test that proves it.
- A reviewer can price the $34 example by hand from ALGORITHM.md alone.

## Latency / execution acceptance
- Per-stage latency budget table agreed (see `docs/PHASES.md`) and copied into DESIGN.md.
- Publish-time complexity limits fixed with numbers (max slots per rule, nesting depth, repeats, rules per version, units per cart).
- Worst-case search size argued: what a 30-line, 500-rule cart can cost, and which mechanism keeps it inside 35 ms / 200k work units.
- Benchmark plan: representative, dense-overlap and adversarial workloads defined.

## Prompt
Do Phase 0 from docs/phases/phase-0.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
| Deliverable | Where |
|---|---|
| Architecture, consistency, failure table, latency budget (2 pages) | `DESIGN.md` |
| Rule schema v1, condition stages, compatibility policy, `pick` semantics, optimization model, speed-ups, worst-case argument, money invariants, trace, verification | `docs/ALGORITHM.md` |
| JSON Schema + examples (all six Aptos templates, plus tiers, spend-X-get-Y, combo) — validated with `jsonschema` | `docs/schema/` |
| Tables, constraints, lock order, checkout/refund/publish transactions, cache protocol, backup/retention | `docs/database.md` |
| Data-plane and control-plane contracts, error codes | `docs/api.md` |
| Trust boundaries, trusted prices, identity, roles, ID lifecycle, revocation, limits | `docs/security.md` |
| ADRs 0001–0008 | `docs/decisions/` |
| Requirement and review-gap traceability (all 12 gaps resolved in design) | `docs/traceability.md` |

Checks: DESIGN.md renders to 2 pages; all internal links resolve; schema examples validate and an invalid rule is rejected.
Design-only: nothing here is verified by running code yet; each row in `docs/traceability.md` names the phase whose test proves it.
