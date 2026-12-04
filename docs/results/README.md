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
| `runs.csv` | One row per solve: approach, workload, sweep dimension and value, seed, proven, total, time, nodes or states, peak heap, error |
| `summary.csv` | Per approach and sweep point: median and p95 time to a proven winner, proof rate, peak memory, fitted growth |
| `complexity.md` | Theoretical complexity next to measured growth |
| `*.svg` | Time and peak memory against cart size, rule count and overlap density |
| `env.txt` | Machine, Go and CP-SAT versions, seeds, settings |

It fails when the production solver's proof rate drops, or its p95 time or peak memory grows by more than 20 % at any sweep point, against `baseline/solvers/`. Seeds are fixed, so totals and proof status reproduce exactly; only timings vary. CSVs are committed; raw solver logs are not.

## Workflow

```sh
scripts/verify.sh phase-2                  # run everything, compare with baseline
scripts/verify.sh phase-2 --set-baseline   # same, then make this run the new baseline
SAVE_CORPUS=1 scripts/verify.sh phase-2    # also keep new fuzz inputs in testdata/fuzz
```

The run fails on any test, vet, schema or fuzz failure, and on a benchmark regression: `sec/op`, `B/op` or `allocs/op` worse than the baseline by more than 20 % with p < 0.05, or any significant increase from a zero baseline (zero-allocation paths). `benchstat` is installed with `go install golang.org/x/perf/cmd/benchstat@latest`; it is a developer tool, not a module dependency.

Compare only runs from the same machine: `env.txt` records it. Set a new baseline at the end of each phase, after its results are recorded, so the next phase is measured against it.

Fuzz inputs the fuzzer found interesting are kept in `<package>/testdata/fuzz/<Target>/` and replay in every plain `go test`.
