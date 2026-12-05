# P3 Hot-Path Benchmarks

All benchmarks were measured on Apple M4 (10 cores, `darwin/arm64`, Go 1.23) and stored under `docs/results/`. Regression checks use `benchstat` with a 20% gate (`p < 0.05`).

## Summary by Package (from `docs/results/phase-6/bench-summary.txt`)

- **`internal/rules`**: 500-rule compile + index build and 0-alloc candidate lookup / stage-1 eligibility (lookup p99 4.0 µs, 0 B/op, 0 allocs/op).
- **`internal/pricing`**: Branch-and-bound optimizer, component decomposition, Lagrange bounds, exact largest-remainder allocation (`settle` p99 0.05–0.10 ms for 30 lines, 0.17–0.40 ms for 300 units), and SHA-256 trace building.
- **`internal/observability`**: Lock-free fixed-bucket `Histogram.Observe` measured at **4.302 ns/op, 0 B/op, 0 allocs/op** (`BenchmarkHistogramObserve-10`).
- **`internal/httpapi`**: Decode+validate and encode stages stay within budget (`30_lines` decode+validate p95 36.8 µs, encode p95 133.8 µs; `100_lines` decode+validate p95 90.0 µs, encode p95 427.6 µs).
- **`internal/quotes` / `internal/checkout` / `internal/catalog`**: Regression-checked against Phase 5 baseline with no confirmed >20% regressions (`docs/results/phase-6/compare.txt`).

## Raw Files

- Phase 5 baseline: `docs/results/phase-5/bench.txt`
- Phase 6 comparison: `docs/results/phase-6/compare.txt`, `docs/results/phase-6/bench-summary.txt`
