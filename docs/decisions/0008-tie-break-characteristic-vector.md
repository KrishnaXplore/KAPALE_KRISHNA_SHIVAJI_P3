# ADR 0008: Tie-break compares chosen rules as a vector in tie order

Status: accepted (phase 0)

## Context
Equal totals need one deterministic winner. A 'sorted list, shorter prefix wins' rule does not decompose across independent components, which would block decomposition.

## Alternatives considered
- **Sorted applied-rule list, shorter prefix wins** (earlier draft): intuitive, but does not decompose across independent components, which would forbid decomposition and memoization.
- **Lowest total, then fewest rules**: simple, but ignores priority, which the brief asks for.
- **Random or first-found**: non-deterministic — rejected.

## Decision
Compare total; then, in tie order (priority desc, id asc), the first rule where candidates differ — the candidate that includes it wins; then canonical unit assignment.

## Consequences
Higher priority always wins ties; the rule decomposes, so components can be solved separately and memoized.
