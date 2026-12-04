# Phase 2d: Harness + load

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Time budget** | 2 h |
| **Result / commit** | — |

## Scope
Generator, invariant checker, k6 script, chaos scripts; **repeat the publish-mid-load test at full k6 load**

## Done when
p95 reported with achieved rate and errors. If p95 ≥ 50 ms: **marked unmet**, profile captured, fix identified → **Level 2 done** either way, with an honest status

## Prompt
Phase 2d. Read docs/ALGORITHM.md §4 and the DESIGN.md failure table. Build harness/ (generator, invariant checker, k6 script, chaos scripts). Run the load test with a publish mid-load. Report p95, achieved rate and errors; if p95 ≥ 50 ms, mark it unmet and capture a profile and fix. Commit, report briefly.

## Result
_Fill in after the phase passes: files changed, test result, commit hash, anything deferred._
