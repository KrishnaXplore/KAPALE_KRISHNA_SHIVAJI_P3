# Phase 1a: Rules

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☑ |
| **Time budget** | 1.5 h |
| **Result / commit** | 55 tests pass (race), 94.9% coverage · `887675f` |

## Scope
`internal/rules`: model for **all six rule types**, publish-time validation, compile and index

## Done when
Invalid rules rejected with every error listed; every type parses and compiles

## Prompt
Phase 1a. Read docs/ALGORITHM.md §1. Build internal/rules: model for all six rule types, validation, compile/index. Add tests, run `go test ./internal/rules`, commit, report briefly.

## What was built
| File | Contents |
|---|---|
| `internal/rules/model.go` | Six rule types, `Rule`, `Selector`, `Requirement`, `Benefit`, half-open `Window`, branch/channel matching |
| `internal/rules/parse.go` | `Parse`: strict JSON decode, every error collected with index, rule ID and field; percent → basis points from the JSON text |
| `internal/rules/compile.go` | `Compile`/`CompileJSON`: tie order (priority desc, id asc), SKU and category indexes over every selector, cart-wide list, SHA-256 checksum, `Candidates()` |
| `internal/rules/rules_test.go`, `testdata/valid_all_types.json` | All six types (incl. the brief's X and Y), 35 invalid-rule cases, error attribution, tie order, candidate lookup, window edges |

## Publish format (JSON field names)
| Type | Type-specific fields |
|---|---|
| `percent_off` | `target` {`sku`\|`category`}, `percent` (0–100, ≤2 decimals), `min_qty` (default 1) |
| `amount_off` | `target`, `amount` (minor units per unit), `min_qty` |
| `bxgy` | `buy` {selector, `qty`}, `get` {selector, `qty`} |
| `bundle` | `components` [{selector, `qty`}], `price` (minor units) |
| `order_threshold` | `min_subtotal`, one of `percent` or `amount` |
| `nth_visit` | `n`, one of `percent` or `amount` |

Common fields: `id`, `type`, `priority`, `exclusivity_group`, `stackable`, `window` {`from`, `to`} (RFC 3339, half-open), `branches`, `channels` (omitted = all), `limit` {`per_customer_days`}.

## Decisions
- Errors are collected, not fail-fast, so a bad publish is fixed in one pass.
- `Candidates()` does not filter by window, branch, channel or facts; that is the pricing context's job (1b).
