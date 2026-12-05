# P3 Load and Latency Report

Target: **200 req/s, 500 active promotions, 30-line carts, end-to-end p95 < 50 ms**.

## Measured Results

| Check | Measured | Target | Source |
|---|---|---|---|
| API overhead (30 lines, stubbed) | p50 123 µs, p95 296 µs | < 2 ms p95 | `docs/results/phase-6/api.txt` |
| API overhead (100 lines, stubbed) | p50 366 µs, p95 546 µs | < 2 ms p95 | `docs/results/phase-6/api.txt` |
| Gateway overhead (200 req/s, 2 replicas) | p50 +100 µs, p95 −54 µs | < 1 ms p95 | `docs/results/phase-6/api.txt` |
| Keep-alive reuse (60 s @ 200 req/s) | 0 new conns after warm-up (15,103 reused) | ≤ pool size | `docs/results/phase-6/api.txt` |
| Rate-limit isolation (`429` p95) | 112 µs (quiet principal unaffected) | < 1 ms p95 | `docs/results/phase-6/api.txt` |
| Quote load steady (200 req/s, 1m × 2) | write-total p95 3.33–3.58 ms; e2e p95 8.70–9.74 ms | write < 8 ms; e2e < 50 ms | `docs/results/phase-6/quoteload-final.txt` |
| Simulation isolation (6 sims × 10,400 carts) | write-total p95 4.35–4.42 ms; e2e p95 9.24–9.44 ms (−3.1%) | ≤ +10% e2e p95 | `docs/results/phase-6/quoteload-final.txt` |
| Observability overhead (`P3_OBSERVABILITY=on` vs `off`) | 30L p50 118.8 vs 118.0 µs; p95 167.6 vs 188.5 µs | < 0.2 ms p95 | `docs/results/phase-7/obs-{on,off}.txt` |
| Compose PITR backup & restore drill | RPO = 0 rows (265/265), RTO = 1.12 s | RPO 0 | `docs/results/phase-7/restore.txt` |
| Compose kill-replica-2 under 180 req/s | 2,158 ok, 0 errors (0.00%) | 0 failed requests | `docs/results/phase-8/gateway-kill-replica.txt` |
| Compose SIGTERM drain replica-1 under 180 req/s | 1,800 ok, 0 errors (0.00%) | 0 failed requests | `docs/results/phase-7/sigterm-drain.txt` |

## Notes and Open Limits

- Dense-overlap adversarial carts can exceed the 200,000-unit work budget and return `503 search_budget_exceeded` explicitly (Phase 2 documented limitation).
- `k6` was not installed on the local machine; `harness/load/quote_load.js` is shipped for k6 runs, and live Compose gateway load was measured with `harness/chaos load`.
