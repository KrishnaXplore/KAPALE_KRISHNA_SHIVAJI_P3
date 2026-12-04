# Verification results

Raw output of `scripts/verify.sh`, kept so every claim in a phase file can be checked and every later run compared.

| Folder | Contents |
|---|---|
| `phase-N/` | One full run at the end of phase N |
| `baseline/` | `bench.txt` and `env.txt` of the run every new run is compared with |

Each run folder holds:

| File | What it is |
|---|---|
| `env.txt` | Date, commit, Go version, OS, CPU, settings |
| `checks.txt` | gofmt, go vet, JSON Schema check |
| `test.txt` | `go test -race -v ./...` |
| `fuzz.txt` | Every `Fuzz` target, `FUZZTIME` each |
| `bench.txt` | Raw `go test -bench -benchmem`, `COUNT` runs each (benchstat input) |
| `bench-summary.txt` | `benchstat` medians with confidence intervals |
| `compare.txt` | `benchstat` baseline vs this run, and the regression verdict |

## Solver comparison (from Phase 2)

`scripts/compare-solvers.sh <label> [--set-baseline]` writes `docs/results/<label>/solvers/`:

| File | What it is |
|---|---|
| `runs.csv` | Solver, fixture, seed, sweep point, run mode, result status, stop reason, total, elapsed time, solver-specific counters |
| `summary.csv` | Supported attempts, unsupported cases, proof rate, latency percentiles, memory per solver and point |
| `complexity.md` | Derived bounds, assumptions, interpretation of observed scaling |
| `*.svg` | Time to proof, proof rate and memory across the three sweeps |
| `env.txt` | Commit, hardware, Go and solver versions, fixtures, seeds, CPU and concurrency settings, budgets |

A deterministic work-budget run checks that Go solver outcomes reproduce exactly; separate wall-clock runs measure latency and proof rate, whose cutoffs can vary between runs. CSVs are committed; raw solver logs are not.

## Regressions

Both scripts exit non-zero on a regression against `baseline/`: for `verify.sh`, `sec/op`, `B/op` or `allocs/op` more than 20 % worse with p < 0.05, or any significant increase from zero; for `compare-solvers.sh`, a drop in the production solver's proof rate or a rise above 20 % in p95 latency or peak memory at a comparable point. The failure is **unconfirmed** until repeat runs on the same machine confirm or clear it. The baseline changes only with `--set-baseline`, after the checks pass and the results are reviewed.

## Workflow

```sh
scripts/verify.sh phase-2                  # run everything, compare with baseline
scripts/verify.sh phase-2 --set-baseline   # same, then make this run the new baseline
SAVE_CORPUS=1 scripts/verify.sh phase-2    # also keep new fuzz inputs in testdata/fuzz
```

The run fails on any test, vet, schema or fuzz failure, and on a benchmark regression (see Regressions). `benchstat` is installed with `go install golang.org/x/perf/cmd/benchstat@latest`; it is a developer tool, not a module dependency.

Compare only runs from the same machine: `env.txt` records it. Set a new baseline at the end of each phase, after its results are recorded, so the next phase is measured against it.

Fuzz inputs the fuzzer found interesting are kept in `<package>/testdata/fuzz/<Target>/` and replay in every plain `go test`.
