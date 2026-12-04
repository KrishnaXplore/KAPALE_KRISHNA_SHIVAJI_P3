# Agent instructions (P3 pricing engine)

**Source of truth:** `DESIGN.md` (architecture), `docs/ALGORITHM.md` (rules, search, money), `docs/database.md`, `docs/api.md`, `docs/security.md`, `docs/decisions/`. `INSTRUCTIONS.md` holds the Aptos brief and rubric. `docs/PHASES.md` is the build plan. Read only the sections a task names; don't re-read whole docs.

Use docs/PHASES.md for scope and pass conditions. Work only on the requested phase.

## Stack
Go 1.23 · stdlib `net/http` · `jackc/pgx/v5` (no ORM) · PostgreSQL 16 · Docker Compose · k6 · `pgregory.net/rapid` for property tests.

## Layout (create a package only when its feature lands)
```
cmd/p3/                 one binary: `p3 gateway` | `p3 replica` | `p3 migrate`
internal/rules/         schema v1 decode, validation, condition staging, compile, index
internal/pricing/       optimizer, compat policy, allocation, trace (+ testdata/ golden carts)
internal/quotes/        quote creation, replay
internal/checkout/      redeem, refunds
internal/control/       drafts, simulate, publish, revoke
internal/postgres/      queries, transactions; migrations/ at repo root
internal/httpapi/       replica HTTP handlers
internal/gateway/       auth, rate limit, version stamping, routing
internal/observability/ metrics, logging, tracing
harness/                generator, oracle, solvers (comparison solvers), golden, invariants, concurrency, chaos, load
docs/                   ALGORITHM, database, api, security, decisions/, schema/, phases/
```

## Hard rules
- `internal/pricing` and `internal/rules` are pure: no HTTP, no SQL, no clock, no randomness. Time and facts are inputs.
- Money is `int64` minor units; percentages are basis points; no floats anywhere in pricing.
- Never depend on Go map iteration order; sort explicitly.
- Concurrency SQL stays visible in `internal/postgres`; no ORM.
- Every bug fix or rule type gets a regression test (golden cart in `internal/pricing/testdata/`).
- Respect the per-stage latency budget in docs/PHASES.md. Hot-path code ships benchmarks (ns/op, B/op, allocs/op) with representative and adversarial cases; report measured numbers, never estimates.
- Rules are composable config (typed DSL, no executable code). New behaviour is a new primitive, never a special case in the optimizer.
- If an implementation forces a design change, update `DESIGN.md`/`docs/ALGORITHM.md` in the same commit and say why.

## Commands
- Test: `go test ./...` (race: `go test -race ./...`)
- Bench: `go test -bench=. ./internal/pricing`
- Stack: `docker compose up --build`
- Verify and compare: `scripts/verify.sh <label> [--set-baseline]` (all checks, raw results in `docs/results/<label>/`, benchmark regression gate; see `docs/results/README.md`)

## Working style
- One task per prompt. Change only the packages the task names.
- Report briefly: files changed, test result. No long summaries.
- Commit at least every 2 hours with a message that says why.
