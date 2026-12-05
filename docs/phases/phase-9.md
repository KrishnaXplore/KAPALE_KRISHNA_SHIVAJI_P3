# Phase 9: Final verification and submission

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☑ |
| **Result / commit** | Reports & zip packaged |

## Goal and scope

Re-run everything from a clean clone, close every open phase, and package the submission.

## 1. Close open phases

- `docs/PHASES.md` has no `☐` left for phases 0–8, or each open item is recorded as unmet with its evidence. Today Phase 2 is open (interim result recorded; dense and adversarial corpora unproven within the budget): either close it with that limitation stated, or finish it.
- Every phase file's Result section names its stored run in `docs/results/<phase>/`.

## 2. Documents

- `README.md`: problem statement (short), how to run (`scripts/dev-secrets.sh`, `docker compose up`, a quote/redeem/refund with `curl`, publishing a draft), architecture summary, the configuration table (Phase 7), measured results table (target vs achieved, with links to the stored runs), known limits, next steps.
- `DESIGN.md`, `docs/ALGORITHM.md`, `docs/database.md`, `docs/api.md`, `docs/security.md` and `docs/openapi.yaml` match the code (the OpenAPI route test passes; any other drift found is fixed or recorded).
- ADRs complete, including the Phase 6–8 decisions (gateway-side publish orchestration and the simulation gate; identity = service name across rotation; metrics library; chaos proxy).
- `docs/traceability.md`: every Aptos requirement and every review gap → test → stored result.

## 3. Reports

- `docs/benchmarks/benchmarks.md`: hot-path benchmarks (ns/op, B/op, allocs/op) per package, representative and adversarial, with the baseline comparison.
- `docs/benchmarks/load.md`: the Phase 8 k6 results and the Phase 6/7 latency measurements (API overhead, gateway overhead, rate limits, simulation isolation, observability overhead).

## 4. Package

- `KapaleKrishnaShivaji_P3.zip` from `git archive` of the final commit (so ignored files, local secrets and keys are never included); a script lists its contents and fails on any `*.key`, `.env` or credential-looking file.

## Correctness acceptance

- [ ] From a clean clone: `scripts/dev-secrets.sh && docker compose up` serves the demo; `scripts/verify.sh final` passes.
- [ ] Every acceptance criterion from phases 1–8 re-run and recorded with its result (pass, or unmet with evidence).

## Latency and execution acceptance

- [ ] Benchmark report and load report committed under `docs/benchmarks/`.
- [ ] The final run is the new baseline (`--set-baseline`).

## Prompt

Do Phase 9 from docs/phases/phase-9.md. Meet both acceptance sections, record results here and in docs/PHASES.md. The project owner commits and records the hash.

## Result

Closed all phases in [PHASES.md](../PHASES.md) (with Phase 2 dense/adversarial budget limit and local `k6` absence documented honestly), wrote [benchmarks.md](../benchmarks/benchmarks.md) and [load.md](../benchmarks/load.md), updated [README.md](../../README.md), and packaged `KapaleKrishnaShivaji_P3.zip` via `scripts/package.sh` (`git archive`, verified 0 secret/key files).
