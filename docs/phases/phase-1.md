# Phase 1: Dynamic rule language

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Result / commit** | — |

## Goal and scope
Build the typed, composable rule language: parse → validate → classify → compile → index. Packages: `internal/rules` (split into `schema`, `conditions`, `selectors`, `compile`, `index` only when each has real code).

## Deliverables
- Strict JSON decoding (unknown fields rejected, numbers exact, no floats); every error collected with path (`rules[3].pattern[1].select.all[0]`).
- Condition AST with `all` / `any` / `not` and typed leaf predicates; selector AST over item attributes (SKU, category, brand, tags, price range).
- Stage classifier; rejects conditions that cannot be staged.
- Compiler: conditions → flat instruction plans (no reflection, no map iteration at evaluation); selectors → precomputed match functions.
- Inverted index: attribute value → rule bitset; candidate lookup by OR of bitsets.
- Publish-time complexity limits enforced.
- Version checksum (SHA-256 of canonical JSON).

## Correctness acceptance
- The six Aptos rule types, plus tiered, spend-X-get-gift and weekday combo, all expressed as config and compiled.
- ≥ 50 invalid-rule cases, each rejected with the right path; multiple errors reported in one pass.
- Fuzz test on the parser: no panics, no accepted invalid rule.
- Compiled rule sets are immutable and race-free (`go test -race`).

## Latency / execution acceptance
- Compile 500 rules < 50 ms.
- Candidate lookup for a 30-line cart over 500 rules: p99 < 0.5 ms, ≤ 2 allocations.
- Stage-1 eligibility evaluation: zero allocations per rule.
- Benchmarks committed with ns/op, B/op, allocs/op.

## Prompt
Do Phase 1 from docs/phases/phase-1.md. Meet both acceptance sections, commit, and record results here and in docs/PHASES.md.

## Result
_Fill in after the phase passes: files changed, tests, benchmark numbers, commit hash, anything deferred._
