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
#   quoteload.txt quote-write load test (harness/quoteload)
#   checkout.txt checkout latency and concurrency measurements without -race
#                (uncontended redeem p95 gate, 200-way races, cache under load)
#   api.txt      API overhead p95 (stubbed services), gateway overhead and
#                keep-alive at LOAD_RATE, rate-limit isolation (no -race)
#
# PostgreSQL: a throwaway PostgreSQL 16 container (PG_IMAGE) serves the
# database tests (P3_TEST_DATABASE_URL, with P3_REQUIRE_DB=1 so they fail
# rather than skip) and the load test; it is removed on exit. Docker or
# the database being unavailable fails the verification.
#
# Fails on any test, vet, schema or fuzz failure, and on a benchmark
# regression: time/op (sec/op), B/op or allocs/op worse than the baseline
# by more than MAX_REGRESSION percent with p < 0.05 (docs/PHASES.md,
# measurement rules). --set-baseline copies this run to docs/results/baseline.
#
# Settings (environment): COUNT=6 BENCHTIME=1s FUZZTIME=60s MAX_REGRESSION=20
# LOAD_RATE=200 LOAD_DURATION=60s (per run; 2 runs per mode) PG_IMAGE=postgres:16-alpine
# TEST_TIMEOUT=30m (per test binary). The oracle and solver sweeps run their
# carts on every core (harness/par; -oracle.workers, -bf.workers, -dp.workers,
# -cpsat.procs), combining results in seed order so logs match a sequential
# run. Benchmark packages run in parallel (scripts/bench.sh); a regression
# seen under that contention is rerun alone before it can fail the run. The
# load test, the checkout latency and the API measurement steps stay
# sequential. The race tests (two shells) and fuzzing (one shell) run at the
# same time: they check correctness only, so contention is harmless.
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
LOAD_RATE=${LOAD_RATE:-200}
LOAD_DURATION=${LOAD_DURATION:-60s}
PG_IMAGE=${PG_IMAGE:-postgres:16-alpine}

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
  echo "settings:   COUNT=$COUNT BENCHTIME=$BENCHTIME FUZZTIME=$FUZZTIME MAX_REGRESSION=$MAX_REGRESSION% TEST_TIMEOUT=$TEST_TIMEOUT LOAD_RATE=$LOAD_RATE LOAD_DURATION=$LOAD_DURATION"
} | tee "$out/env.txt"

step "database ($PG_IMAGE in Docker)"
pg_name="p3-verify-$$"
cleanup() { docker rm -f "$pg_name" >/dev/null 2>&1 || true; }
trap cleanup EXIT
docker run -d --rm --name "$pg_name" -e POSTGRES_USER=p3 -e POSTGRES_PASSWORD=p3 -e POSTGRES_DB=p3 \
  -p 127.0.0.1::5432 "$PG_IMAGE" -c fsync=on -c synchronous_commit=on >/dev/null \
  || { echo "FAIL: database unavailable (docker run $PG_IMAGE failed)"; exit 1; }
ready=0
for _ in $(seq 1 60); do
  # Over TCP: the image's init server listens on the socket only, so this
  # waits for the real server.
  if docker exec "$pg_name" pg_isready -q -h 127.0.0.1 -U p3 -d p3; then ready=1; break; fi
  sleep 1
done
[ "$ready" = 1 ] || { echo "FAIL: database unavailable (not ready after 60s)"; exit 1; }
pg_port=$(docker port "$pg_name" 5432/tcp | sed -n '1s/.*://p')
export P3_TEST_DATABASE_URL="postgres://p3:p3@127.0.0.1:$pg_port/p3?sslmode=disable"
export P3_REQUIRE_DB=1
echo "postgres:   $(docker exec "$pg_name" postgres --version) on 127.0.0.1:$pg_port" | tee -a "$out/env.txt"

step "format, vet, schema"
{
  unformatted=$(gofmt -l cmd internal harness 2>/dev/null || true)
  if [ -n "$unformatted" ]; then echo "gofmt: needs formatting:"; echo "$unformatted"; exit 1; fi
  echo "gofmt: ok"
  go vet ./...
  echo "go vet: ok"
  python3 docs/schema/check.py | tail -1
} 2>&1 | tee "$out/checks.txt"

step "tests (race) and fuzz ($FUZZTIME per target): 3 shells at once"
# Correctness only, so contention is harmless: shell 1 runs the race tests
# of the heavy sweeps (harness, pricing), shell 2 the race tests of every
# other package, shell 3 the fuzz targets one after another. The timing
# steps below run alone afterwards.
par=$(mktemp -d)
all_pkgs=$(go list ./...)
heavy=$(echo "$all_pkgs" | grep -E '/harness/|/internal/pricing$' || true)
rest=$(echo "$all_pkgs" | grep -vE '/harness/|/internal/pricing$' || true)
ncpu=$(getconf _NPROCESSORS_ONLN)
fuzz_par=$(( ncpu / 3 > 0 ? ncpu / 3 : 1 ))
for pkg in $all_pkgs; do
  for target in $(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true); do
    echo "$pkg $target"
  done
done > "$par/targets"
# shellcheck disable=SC2086
( rc=0; go test -race -count=1 -timeout "$TEST_TIMEOUT" -v $heavy > "$par/test-heavy.txt" 2>&1 || rc=$?; echo "$rc" > "$par/heavy.rc" ) &
# shellcheck disable=SC2086
( rc=0; go test -race -count=1 -timeout "$TEST_TIMEOUT" -v $rest > "$par/test-rest.txt" 2>&1 || rc=$?; echo "$rc" > "$par/rest.rc" ) &
(
  while read -r pkg target; do
    rc=0
    go test "$pkg" -run '^$' -fuzz "^$target\$" -fuzztime "$FUZZTIME" -parallel "$fuzz_par" > "$par/$target.log" 2>&1 || rc=$?
    echo "exit $rc" >> "$par/$target.log"
  done < "$par/targets"
) &
wait
cat "$par/test-heavy.txt" "$par/test-rest.txt" > "$out/test.txt"
grep -E '^(ok|FAIL|---)|no test files' "$out/test.txt" | grep -v -- '--- PASS' | tail -20 || true
printf 'top-level tests passed: %s\n' "$(grep -c -- '^--- PASS' "$out/test.txt")"
: > "$out/fuzz.txt"
fuzz_failed=0
while read -r pkg target; do
  echo "-- $pkg $target" | tee -a "$out/fuzz.txt"
  tail -4 "$par/$target.log" | tee -a "$out/fuzz.txt"
  if ! grep -q '^exit 0$' "$par/$target.log"; then fuzz_failed=1; fi
  if [ "${SAVE_CORPUS:-0}" = 1 ]; then
    src="$(go env GOCACHE)/fuzz/$pkg/$target"
    dst="$(go list -f '{{.Dir}}' "$pkg")/testdata/fuzz/$target"
    if [ -d "$src" ]; then mkdir -p "$dst" && cp -n "$src"/* "$dst"/ 2>/dev/null || true; fi
    echo "corpus saved: $(ls "$dst" | wc -l | xargs) inputs in ${dst#$root/}" | tee -a "$out/fuzz.txt"
  fi
done < "$par/targets"
heavy_rc=$(cat "$par/heavy.rc"); rest_rc=$(cat "$par/rest.rc")
rm -rf "$par"
if [ "$heavy_rc" != 0 ] || [ "$rest_rc" != 0 ]; then
  grep -E -- '--- FAIL|^FAIL|panic:|DATA RACE' "$out/test.txt" | head -40; echo "FAIL: tests"; exit 1
fi
[ "$fuzz_failed" = 0 ] || { echo "FAIL: fuzzing"; exit 1; }

step "checkout latency and concurrency (no race detector)"
go test -count=1 -timeout "$TEST_TIMEOUT" -v -run 'TestUncontendedLatency|TestRace|TestCacheUnderLoad' ./internal/checkout > "$out/checkout.txt" 2>&1 \
  || { tail -40 "$out/checkout.txt"; exit 1; }
grep -E '_test.go|^(ok|FAIL|---)' "$out/checkout.txt"

step "API and gateway measurements (no race detector)"
{
  go test -count=1 -timeout "$TEST_TIMEOUT" -v -run 'TestAPIOverheadP95|TestStageP95' ./internal/httpapi &&
  P3_MEASURE=1 P3_MEASURE_DURATION="$LOAD_DURATION" go test -count=1 -timeout "$TEST_TIMEOUT" -v \
    -run 'TestGatewayOverhead|TestRateLimitIsolation' ./internal/gateway
} > "$out/api.txt" 2>&1 || { tail -40 "$out/api.txt"; exit 1; }
grep -E '_test.go|^(ok|FAIL|---)' "$out/api.txt"

step "quote-write load ($LOAD_RATE/s, $LOAD_DURATION per run; steady, with publishes, with simulations)"
docker exec "$pg_name" psql -q -U p3 -c 'CREATE DATABASE quoteload'
go run ./harness/quoteload -database-url "postgres://p3:p3@127.0.0.1:$pg_port/quoteload?sslmode=disable" \
  -rate "$LOAD_RATE" -duration "$LOAD_DURATION" -modes steady,with-publishes,with-simulations | tee "$out/quoteload.txt"

step "benchmarks (count $COUNT, benchtime $BENCHTIME; parallel, regressions confirmed sequentially)"
# scripts/bench.sh: up to three packages at once, then a quiet sequential rerun of
# any package with a flagged regression; only a confirmed one fails.
if [ "$base" != "$out" ]; then
  COUNT=$COUNT BENCHTIME=$BENCHTIME MAX_REGRESSION=$MAX_REGRESSION scripts/bench.sh "$out" "$base"
else
  COUNT=$COUNT BENCHTIME=$BENCHTIME scripts/bench.sh "$out"
fi
sed -n 1,40p "$out/bench-summary.txt"

if [ "$set_baseline" = "--set-baseline" ]; then
  mkdir -p "$base"
  cp "$out/env.txt" "$out/bench.txt" "$base/"
  echo "baseline set from $label"
fi

step "done: results in $out"
