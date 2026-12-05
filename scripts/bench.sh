#!/usr/bin/env bash
# bench.sh: benchmarks and the regression gate, fast.
#
#   scripts/bench.sh <out-dir> [<baseline-dir>]
#
# Pass 1 runs every package's benchmarks at the same time (BENCH_JOBS
# packages at once, default: all), so wall time is the slowest package,
# not the sum. Contention inflates some timings, so a regression found in
# pass 1 is not trusted: pass 2 reruns only the packages with a flagged
# benchmark, one at a time on a quiet machine, replaces their results and
# compares again. Only a regression that survives the quiet rerun fails.
# Database benchmarks need P3_TEST_DATABASE_URL.
#
# Settings: COUNT=6 BENCHTIME=1s MAX_REGRESSION=20 BENCH_JOBS=<packages>
#
# Writes <out-dir>/bench.txt, bench-summary.txt, compare.txt (and
# bench-pass1.txt, the parallel run, when pass 2 replaced anything).

set -euo pipefail

out=${1:?usage: scripts/bench.sh <out-dir> [<baseline-dir>]}
base=${2:-}
COUNT=${COUNT:-6}
BENCHTIME=${BENCHTIME:-1s}
MAX_REGRESSION=${MAX_REGRESSION:-20}
cd "$(dirname "$0")/.."
case "$out" in /*) ;; *) out="$PWD/$out" ;; esac
benchstat=$(command -v benchstat || echo "$(go env GOPATH)/bin/benchstat")
mkdir -p "$out/bench-pkg"
rm -f "$out"/bench-pkg/*

pkgs=()
for p in $(go list ./...); do
  # Capture first: with pipefail, grep -q closing the pipe early would fail it.
  list=$(go test -list '^Benchmark' "$p" 2>/dev/null || true)
  if grep -q '^Benchmark' <<<"$list"; then pkgs+=("$p"); fi
done
BENCH_JOBS=${BENCH_JOBS:-${#pkgs[@]}}

file() { echo "$out/bench-pkg/$(echo "$1" | tr / _).txt"; }
run() { # package → its file; exit status kept
  go test -run '^$' -bench . -benchmem -count "$COUNT" -benchtime "$BENCHTIME" "$1" > "$(file "$1")" 2>&1
}
combine() { : > "$out/bench.txt"; for p in "${pkgs[@]}"; do cat "$(file "$p")" >> "$out/bench.txt"; done; }

# regressions <old> <new>: one line per significant regression over the limit.
regressions() {
  "$benchstat" -format csv "$1" "$2" 2>/dev/null | awk -F, -v lim="$MAX_REGRESSION" '
    /^,/ { unit = $2; next }
    unit !~ /^(sec\/op|B\/op|allocs\/op)$/ { next }
    $6 ~ /^\+[0-9.]+%$/ {
      d = substr($6, 2); sub(/%/, "", d)
      if (d + 0 > lim) print unit ": " $1 " " $6 " (" $7 ")"
      next
    }
    $6 == "?" && $2 + 0 == 0 && $4 + 0 > 0 {
      p = $7; sub(/^p=/, "", p); sub(/ .*/, "", p)
      if (p + 0 < 0.05) print unit ": " $1 " 0 -> " $4 " (" $7 ")"
    }'
}

echo "pass 1: ${#pkgs[@]} packages, $BENCH_JOBS at once (count $COUNT, benchtime $BENCHTIME)"
start=$SECONDS
export -f run file; export out COUNT BENCHTIME
printf '%s\n' "${pkgs[@]}" | xargs -P "$BENCH_JOBS" -I{} bash -c 'run "$1" || { echo "FAIL: $1"; tail -20 "$(file "$1")"; exit 255; }' _ {}
combine
echo "pass 1 took $((SECONDS - start)) s"
"$benchstat" "$out/bench.txt" > "$out/bench-summary.txt"

if [ -z "$base" ] || [ ! -f "$base/bench.txt" ]; then
  echo "(no baseline: nothing to compare)"
  exit 0
fi

# Packages with a benchmark the baseline lacks have nothing to be flagged
# against, so their pass-1 numbers are always contended: rerun them quietly.
fresh=()
for p in "${pkgs[@]}"; do
  for n in $(grep -oE '^Benchmark[^[:space:]]+' "$(file "$p")" | sed 's/-[0-9]*$//' | sort -u); do
    if ! grep -qE "^${n}(-[0-9]+)?[[:space:]]" "$base/bench.txt"; then fresh+=("$p"); break; fi
  done
done
if [ ${#fresh[@]} -gt 0 ]; then
  echo "new benchmarks (no baseline): rerunning ${fresh[*]} one at a time"
  for p in "${fresh[@]}"; do run "$p" || { tail -20 "$(file "$p")"; exit 1; }; done
  combine
  "$benchstat" "$out/bench.txt" > "$out/bench-summary.txt"
fi

found=$(regressions "$base/bench.txt" "$out/bench.txt")
if [ -n "$found" ]; then
  echo "pass 1 flagged (under contention, unconfirmed):"; echo "$found"
  cp "$out/bench.txt" "$out/bench-pass1.txt"
  # Packages holding a flagged benchmark (name without the -N cpu suffix).
  names=$(echo "$found" | awk '$2 != "geomean" {print $2}' | sed 's/-[0-9]*$//' | sort -u)
  rerun=()
  for p in "${pkgs[@]}"; do
    for n in $names; do
      if grep -qE "^Benchmark${n}(-[0-9]+)?[[:space:]]" "$(file "$p")"; then rerun+=("$p"); break; fi
    done
  done
  if [ ${#rerun[@]} -eq 0 ]; then echo "FAIL: flagged benchmarks not found in any package"; exit 1; fi
  echo "pass 2: rerunning ${#rerun[@]} package(s) one at a time: ${rerun[*]}"
  for p in "${rerun[@]}"; do run "$p" || { tail -20 "$(file "$p")"; exit 1; }; done
  combine
  "$benchstat" "$out/bench.txt" > "$out/bench-summary.txt"
fi

"$benchstat" "$base/bench.txt" "$out/bench.txt" > "$out/compare.txt"
found=$(regressions "$base/bench.txt" "$out/bench.txt")
if [ -n "$found" ]; then
  { echo "REGRESSION over ${MAX_REGRESSION}% (confirmed by a sequential rerun):"; echo "$found"; } | tee -a "$out/compare.txt"
  exit 1
fi
echo "no regression over ${MAX_REGRESSION}%" | tee -a "$out/compare.txt"
