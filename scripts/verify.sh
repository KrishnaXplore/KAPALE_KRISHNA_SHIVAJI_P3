#!/usr/bin/env bash
# verify.sh: run every check, store the raw results, compare with the baseline.
#
#   scripts/verify.sh <label> [--set-baseline]
#
# Writes docs/results/<label>/:
#   env.txt      machine, OS, Go version, commit, settings
#   checks.txt   gofmt, go vet, JSON Schema check
#   test.txt     go test -race -v ./...
#   fuzz.txt     every Fuzz target for FUZZTIME
#   bench.txt    go test -bench, COUNT runs each (benchstat input)
#   compare.txt  benchstat: baseline vs this run (when a baseline exists)
#
# Fails on any test, vet, schema or fuzz failure, and on a benchmark
# regression: time/op (sec/op), B/op or allocs/op worse than the baseline
# by more than MAX_REGRESSION percent with p < 0.05 (docs/PHASES.md,
# measurement rules). --set-baseline copies this run to docs/results/baseline.
#
# Settings (environment): COUNT=6 BENCHTIME=1s FUZZTIME=60s MAX_REGRESSION=20
# TEST_TIMEOUT=30m (per test binary: the oracle sweeps exceed go test's
# default 10m under -race)
# SAVE_CORPUS=1 copies the fuzzer's new interesting inputs into
# testdata/fuzz/<Target>, so plain `go test` replays them from then on.

set -euo pipefail

label=${1:?usage: scripts/verify.sh <label> [--set-baseline]}
set_baseline=${2:-}
COUNT=${COUNT:-6}
BENCHTIME=${BENCHTIME:-1s}
FUZZTIME=${FUZZTIME:-60s}
MAX_REGRESSION=${MAX_REGRESSION:-20}
TEST_TIMEOUT=${TEST_TIMEOUT:-30m}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
out="docs/results/$label"
base="docs/results/baseline"
mkdir -p "$out"
benchstat=$(command -v benchstat || echo "$(go env GOPATH)/bin/benchstat")

step() { printf '\n== %s\n' "$*"; }

step "environment"
{
  echo "label:      $label"
  echo "date (UTC): $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  rev=$(git rev-parse --short HEAD 2>/dev/null || echo none)
  if [ -n "$(git status --porcelain 2>/dev/null)" ]; then rev="$rev (uncommitted changes)"; fi
  echo "commit:     $rev"
  echo "go:         $(go version)"
  echo "os:         $(uname -srm)"
  if [ "$(uname)" = Darwin ]; then
    echo "cpu:        $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cores"
  else
    echo "cpu:        $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) cores"
  fi
  echo "settings:   COUNT=$COUNT BENCHTIME=$BENCHTIME FUZZTIME=$FUZZTIME MAX_REGRESSION=$MAX_REGRESSION% TEST_TIMEOUT=$TEST_TIMEOUT"
} | tee "$out/env.txt"

step "format, vet, schema"
{
  unformatted=$(gofmt -l cmd internal harness 2>/dev/null || true)
  if [ -n "$unformatted" ]; then echo "gofmt: needs formatting:"; echo "$unformatted"; exit 1; fi
  echo "gofmt: ok"
  go vet ./... && echo "go vet: ok"
  python3 docs/schema/check.py | tail -1
} 2>&1 | tee "$out/checks.txt"

step "tests (race)"
go test -race -count=1 -timeout "$TEST_TIMEOUT" -v ./... > "$out/test.txt" 2>&1 || { tail -40 "$out/test.txt"; exit 1; }
grep -E '^(ok|FAIL|---)|no test files' "$out/test.txt" | grep -v -- '--- PASS' | tail -20 || true
printf 'top-level tests passed: %s\n' "$(grep -c -- '^--- PASS' "$out/test.txt")"

step "fuzz ($FUZZTIME per target)"
: > "$out/fuzz.txt"
for pkg in $(go list ./...); do
  for target in $(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true); do
    echo "-- $pkg $target" | tee -a "$out/fuzz.txt"
    go test "$pkg" -run '^$' -fuzz "^$target\$" -fuzztime "$FUZZTIME" 2>&1 | tail -3 | tee -a "$out/fuzz.txt"
    if grep -q '^FAIL\|--- FAIL' <(tail -3 "$out/fuzz.txt"); then exit 1; fi
    if [ "${SAVE_CORPUS:-0}" = 1 ]; then
      src="$(go env GOCACHE)/fuzz/$pkg/$target"
      dst="$(go list -f '{{.Dir}}' "$pkg")/testdata/fuzz/$target"
      if [ -d "$src" ]; then mkdir -p "$dst" && cp -n "$src"/* "$dst"/ 2>/dev/null || true; fi
      echo "corpus saved: $(ls "$dst" | wc -l | xargs) inputs in ${dst#$root/}" | tee -a "$out/fuzz.txt"
    fi
  done
done

step "benchmarks (count $COUNT, benchtime $BENCHTIME)"
go test -run '^$' -bench . -benchmem -count "$COUNT" -benchtime "$BENCHTIME" ./... > "$out/bench.txt" 2>&1 \
  || { tail -20 "$out/bench.txt"; exit 1; }
"$benchstat" "$out/bench.txt" > "$out/bench-summary.txt"
sed -n 1,40p "$out/bench-summary.txt"  # (no pipe into head: with pipefail a closed pipe aborts the script)

if [ -f "$base/bench.txt" ] && [ "$base" != "$out" ]; then
  step "compare with baseline ($(grep -m1 '^label' "$base/env.txt" | awk '{print $2}'))"
  "$benchstat" "$base/bench.txt" "$out/bench.txt" | tee "$out/compare.txt"
  # CSV: unit sections, then rows "name,base,±,new,±,vs base,P". A row is a
  # regression if its delta is positive (worse for these units), above the
  # limit, and significant (benchstat prints "~" when it is not). From a
  # baseline of 0 (zero-allocation paths) benchstat prints "?" instead of a
  # percentage, so any significant increase from 0 is a regression too.
  regressions=$("$benchstat" -format csv "$base/bench.txt" "$out/bench.txt" 2>/dev/null | awk -F, -v lim="$MAX_REGRESSION" '
    /^,/ { unit = $2; next }                       # header row of a unit section
    unit !~ /^(sec\/op|B\/op|allocs\/op)$/ { next }
    $6 ~ /^\+[0-9.]+%$/ {
      d = substr($6, 2); sub(/%/, "", d)
      if (d + 0 > lim) print unit ": " $1 " " $6 " (" $7 ")"
      next
    }
    $6 == "?" && $2 + 0 == 0 && $4 + 0 > 0 {
      p = $7; sub(/^p=/, "", p); sub(/ .*/, "", p)
      if (p + 0 < 0.05) print unit ": " $1 " 0 -> " $4 " (" $7 ")"
    }')
  if [ -n "$regressions" ]; then
    echo "REGRESSION over ${MAX_REGRESSION}% (unconfirmed: repeat the run on this machine to confirm or clear it):" | tee -a "$out/compare.txt"
    echo "$regressions" | tee -a "$out/compare.txt"
    exit 1
  fi
  echo "no regression over ${MAX_REGRESSION}%" | tee -a "$out/compare.txt"
else
  echo "(no baseline yet: run with --set-baseline to store one)"
fi

if [ "$set_baseline" = "--set-baseline" ]; then
  mkdir -p "$base"
  cp "$out/env.txt" "$out/bench.txt" "$base/"
  echo "baseline set from $label"
fi

step "done: results in $out"
