#!/usr/bin/env bash
# Phase 2 solver comparison (docs/phases/phase-2.md §5-6).
#
#   scripts/compare-solvers.sh <label> [--set-baseline]
#
# Runs harness/compare on the fixed-seed corpora and writes
# docs/results/<label>/solvers/: runs.csv, summary.csv, complexity.md,
# compare.txt, *.svg and env.txt. Exits non-zero when two solvers prove
# different winners, a Go solver does not reproduce under its work budget,
# or the production solver regresses against docs/results/baseline/solvers/
# (exit 3: regression, unconfirmed until a repeat run on the same machine
# confirms or clears it). --set-baseline copies this run to the baseline,
# only after it passes.
#
# Environment: CARTS_WORK, CARTS_35MS, CARTS_1S, CARTS_MEM (carts per point),
# CPSAT_WORKERS (default 1, matching the single-threaded Go solvers),
# CPSAT_PYTHON (default .cache/cpsat-venv/bin/python; made by
# scripts/cpsat-setup.sh), QUICK=1 for a smoke run, SOLVERS (default
# dfs-v3,bestfirst,dp,cpsat; dfs-v2 also available), MODES (default
# work,wall-35ms,wall-1s,memory), POINTS (sweeps or point keys; default all).
set -euo pipefail
cd "$(dirname "$0")/.."

label=${1:?usage: scripts/compare-solvers.sh <label> [--set-baseline]}
set_baseline=${2:-}
out=docs/results/$label/solvers
base=docs/results/baseline/solvers
mkdir -p "$out"

py=${CPSAT_PYTHON:-.cache/cpsat-venv/bin/python}
if [[ ! -x $py ]]; then
  echo "compare-solvers: no CP-SAT environment at $py; run scripts/cpsat-setup.sh" >&2
  exit 2
fi

{
  echo "date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "commit: $(git rev-parse HEAD)$(git diff --quiet HEAD -- . ':!docs/results' || echo ' (working tree modified)')"
  echo "go: $(go version)"
  echo "os: $(uname -srm)"
  if [[ $(uname) == Darwin ]]; then
    echo "cpu: $(sysctl -n machdep.cpu.brand_string) ($(sysctl -n hw.ncpu) logical CPUs)"
    echo "memory: $(( $(sysctl -n hw.memsize) / 1073741824 )) GiB"
  else
    echo "cpu: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs) ($(nproc) logical CPUs)"
    echo "memory: $(awk '/MemTotal/ {printf "%d GiB", $2/1048576}' /proc/meminfo)"
  fi
  echo "python: $($py --version 2>&1)"
  echo "ortools: $($py -c 'import ortools; print(ortools.__version__)')"
  echo "cpsat workers: ${CPSAT_WORKERS:-1}"
  echo "go solvers: single goroutine each, run one at a time; GOMAXPROCS default (memory sampler runs beside the solve)"
  echo "fixtures: harness/generator PricingRepresentative (seed 11) swept one dimension at a time:"
  echo "  lines 5,10,30,60,100 (500 rules, 1 per category); rules 50,200,500,1000,2000 (30 lines);"
  echo "  matches 1,3,10,20 per category (30 lines, 1000 rules: 20 matches need 802 eligible rules);"
  echo "  plus PricingDense (seed 12) and PricingAdversarial (seed 13). Cart seeds 0..n-1 per point."
  echo "carts per point: work ${CARTS_WORK:-20}, wall-35ms ${CARTS_35MS:-40}, wall-1s ${CARTS_1S:-20}, memory ${CARTS_MEM:-5}${QUICK:+ (QUICK: 2/2/2/1, base points only)}"
  echo "solvers: ${SOLVERS:-dfs-v3,bestfirst,dp,cpsat}"
  echo "modes: ${MODES:-work,wall-35ms,wall-1s,memory}"
  echo "points: ${POINTS:-all}"
  echo "budgets: work mode: production and best-first 200000 work units, DP 200000 transitions, no clock;"
  echo "  wall-35ms: 35 ms deadline for every solver, production keeps its 200000-unit work budget;"
  echo "  wall-1s and memory: 1 s deadline for every solver, no work budget;"
  echo "  caps: DP 250000 states, best-first 1000000 open nodes (memory stops)"
} > "$out/env.txt"

args=(-out "$out" -cpsat-python "$py" -cpsat-workers "${CPSAT_WORKERS:-1}"
  -solvers "${SOLVERS:-dfs-v3,bestfirst,dp,cpsat}" -modes "${MODES:-work,wall-35ms,wall-1s,memory}" -points "${POINTS:-}"
  -carts-work "${CARTS_WORK:-20}" -carts-35ms "${CARTS_35MS:-40}" -carts-1s "${CARTS_1S:-20}" -carts-mem "${CARTS_MEM:-5}")
[[ -n ${QUICK:-} ]] && args+=(-quick)
[[ $set_baseline != --set-baseline && -d $base ]] && args+=(-baseline "$base")

status=0
go run ./harness/compare "${args[@]}" || status=$?
echo "compare-solvers: results in $out (exit $status)"

if [[ $set_baseline == --set-baseline ]]; then
  if [[ $status -ne 0 ]]; then
    echo "compare-solvers: not setting the baseline: the run failed" >&2
    exit "$status"
  fi
  mkdir -p "$base"
  cp "$out"/{summary.csv,env.txt} "$base"/
  echo "compare-solvers: baseline set from $out"
fi
exit "$status"
