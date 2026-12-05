#!/usr/bin/env bash
# harness/chaos/run.sh: Automates the 7 Phase 8 chaos scenarios against the
# Docker Compose stack and runs harness/invariants after each scenario.
#
# Usage:
#   ./harness/chaos/run.sh [all | 1..7 | scenario-name]
#
# Environment:
#   GATEWAY_URL        Gateway base URL (default: http://127.0.0.1:8080)
#   DATABASE_URL       PostgreSQL URL for harness/invariants (auto-read from .env if unset)
#   LOAD_RATE          Background load req/s (default: 50)
#   SKIP_INVARIANTS    Set to 1 to skip harness/invariants if not yet built

set -euo pipefail

cd "$(dirname "$0")/../.."

GATEWAY_URL="${GATEWAY_URL:-http://127.0.0.1:8080}"
LOAD_RATE="${LOAD_RATE:-50}"
SCENARIO="${1:-all}"

if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

PG_USER="${POSTGRES_USER:-p3}"
PG_PASS="${POSTGRES_PASSWORD:-p3-dev-password}"
PG_DB="${POSTGRES_DB:-p3}"

if [ -z "${DATABASE_URL:-}" ]; then
  PG_PORT=$(docker compose port postgres 5432 2>/dev/null | awk -F: '{print $NF}' || true)
  if [ -n "$PG_PORT" ]; then
    DATABASE_URL="postgres://${PG_USER}:${PG_PASS}@127.0.0.1:${PG_PORT}/${PG_DB}?sslmode=disable"
  else
    DATABASE_URL="postgres://${PG_USER}:${PG_PASS}@127.0.0.1:5432/${PG_DB}?sslmode=disable"
  fi
fi

log() {
  printf '[chaos %s] %s\n' "$(date -u +%H:%M:%S)" "$*"
}

wait_ready() {
  local url="$1"
  local tries="${2:-45}"
  for _ in $(seq 1 "$tries"); do
    if curl -fsS "${url}/readyz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  log "ERROR: ${url}/readyz did not become ready"
  return 1
}

wait_service_healthy() {
  local svc="$1"
  local tries="${2:-45}"
  for _ in $(seq 1 "$tries"); do
    local cid
    cid=$(docker compose ps -q "$svc" 2>/dev/null || true)
    if [ -n "$cid" ]; then
      local st
      st=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid" 2>/dev/null || true)
      if [ "$st" = "healthy" ] || [ "$st" = "running" ]; then
        return 0
      fi
    fi
    sleep 1
  done
  log "ERROR: service $svc did not become healthy"
  return 1
}

check_invariants() {
  local label="$1"
  if [ "${SKIP_INVARIANTS:-0}" = "1" ]; then
    log "SKIP_INVARIANTS=1: skipping invariants after $label"
    return 0
  fi
  if [ ! -d harness/invariants ]; then
    log "WARN: harness/invariants directory not present yet; skipping check after $label"
    return 0
  fi
  log "Running invariant checker after $label..."
  go run ./harness/invariants -database-url "$DATABASE_URL"
  log "Invariants PASSED after $label"
}

issue_service_token() {
  local name="$1"
  local scope="$2"
  local out
  out=$(docker compose exec -T gateway /usr/local/bin/p3 credentials issue \
    --database-url "postgres://${PG_USER}:${PG_PASS}@postgres:5432/${PG_DB}?sslmode=disable" \
    --service "$name" --scope "$scope" 2>/dev/null)
  # Extract token line (last non-empty token or key=value)
  echo "$out" | awk '/token|p3_/{print $NF}' | tail -n 1
}

mint_sso_token() {
  local sub="$1"
  local role="$2"
  go run ./cmd/p3 token --kind sso --key .secrets/demo1.key --sub "$sub" --roles "$role"
}

mint_customer_token() {
  local sub="$1"
  go run ./cmd/p3 token --kind customer --key .secrets/demo1.key --sub "$sub"
}

ensure_tokens() {
  if [ -z "${CHAOS_SVC_TOKEN:-}" ]; then
    CHAOS_SVC_TOKEN=$(issue_service_token "chaos-svc-1" "checkout.service")
  fi
  if [ -z "${CHAOS_SVC_TOKEN_2:-}" ]; then
    CHAOS_SVC_TOKEN_2=$(issue_service_token "chaos-svc-2" "checkout.service")
  fi
  if [ -z "${CHAOS_ADMIN_TOKEN:-}" ]; then
    CHAOS_ADMIN_TOKEN=$(issue_service_token "chaos-admin" "role:admin")
  fi
  if [ -z "${CHAOS_EDITOR_TOKEN:-}" ]; then
    CHAOS_EDITOR_TOKEN=$(mint_sso_token "chaos-editor" "role:editor")
  fi
  if [ -z "${CHAOS_PUBLISHER_TOKEN:-}" ]; then
    CHAOS_PUBLISHER_TOKEN=$(mint_sso_token "chaos-publisher" "role:publisher")
  fi
  if [ -z "${CHAOS_CUSTOMER_TOKEN:-}" ]; then
    CHAOS_CUSTOMER_TOKEN=$(mint_customer_token "cust-chaos-1")
  fi
}

# Scenario 1: Kill a replica mid-quote
scenario_1() {
  log "=== Scenario 1: Kill a replica mid-quote ==="
  wait_ready "$GATEWAY_URL"
  go run ./harness/chaos load -gateway "$GATEWAY_URL" -token "$CHAOS_SVC_TOKEN" -customer-token "$CHAOS_CUSTOMER_TOKEN" \
    -rate "$LOAD_RATE" -duration 18s -redeem-pct 20 &
  local load_pid=$!
  sleep 4
  log "Killing replica-2 mid-quote..."
  docker compose kill replica-2
  sleep 5
  log "Restarting replica-2..."
  docker compose start replica-2
  wait_service_healthy replica-2
  wait "$load_pid"
  check_invariants "scenario-1-kill-replica-mid-quote"
}

# Scenario 2: Kill a replica mid-prepare
scenario_2() {
  log "=== Scenario 2: Kill a replica mid-prepare ==="
  wait_ready "$GATEWAY_URL"
  local idem_key="chaos-midprep-$(date +%s)"

  local create_out draft_id
  create_out=$(curl -fsS -X POST "${GATEWAY_URL}/control/drafts" \
    -H "Authorization: Bearer ${CHAOS_EDITOR_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"kind":"rules","document":{"schema_version":1,"rules":[{"id":"CHAOS_PREP","name":"prep","availability":{"branches":["B00"]},"pattern":[{"slot":"item","select":{"category":{"in":["c00"]}},"qty":1,"role":"target","pick":"any"}],"benefit":{"type":"percent_off","slot":"item","basis_points":500},"policy":{"priority":1}}]}}')
  draft_id=$(python3 -c 'import json,sys; d=json.loads(sys.stdin.read()); print(d.get("draft_id") or d.get("id",""))' <<<"$create_out")
  curl -fsS -X POST "${GATEWAY_URL}/control/drafts/${draft_id}/simulate" \
    -H "Authorization: Bearer ${CHAOS_EDITOR_TOKEN}" \
    -H "Content-Type: application/json" -d '{}' >/dev/null

  log "Killing replica-2 and attempting publish (expect failure)..."
  docker compose kill replica-2
  go run ./harness/chaos publish -gateway "$GATEWAY_URL" -publisher-token "$CHAOS_PUBLISHER_TOKEN" \
    -draft-id "$draft_id" -idempotency-key "$idem_key" -expect-fail

  log "Restarting replica-2 and retrying publish with same Idempotency-Key..."
  docker compose start replica-2
  wait_service_healthy replica-2
  go run ./harness/chaos publish -gateway "$GATEWAY_URL" -publisher-token "$CHAOS_PUBLISHER_TOKEN" \
    -draft-id "$draft_id" -idempotency-key "$idem_key"
  check_invariants "scenario-2-kill-replica-mid-prepare"
}

# Scenario 3: Restart gateway around activation
scenario_3() {
  log "=== Scenario 3: Restart gateway around activation ==="
  wait_ready "$GATEWAY_URL"
  go run ./harness/chaos load -gateway "$GATEWAY_URL" -token "$CHAOS_SVC_TOKEN" -customer-token "$CHAOS_CUSTOMER_TOKEN" \
    -rate "$LOAD_RATE" -duration 20s -redeem-pct 10 -max-err-pct 15 &
  local load_pid=$!
  sleep 3

  go run ./harness/chaos publish -gateway "$GATEWAY_URL" \
    -editor-token "$CHAOS_EDITOR_TOKEN" -publisher-token "$CHAOS_PUBLISHER_TOKEN" &
  local pub_pid=$!
  sleep 1
  log "Restarting gateway around activation..."
  docker compose restart gateway
  wait_ready "$GATEWAY_URL"
  wait "$pub_pid" || true
  wait "$load_pid"
  check_invariants "scenario-3-restart-gateway-activation"
}

# Scenario 4: Drop NOTIFY (pg_terminate_backend on listeners)
scenario_4() {
  log "=== Scenario 4: Drop NOTIFY ==="
  wait_ready "$GATEWAY_URL"

  # Create a temporary credential and verify it works, then terminate LISTEN backends and revoke it.
  local cred_out kid tmp_tok
  cred_out=$(curl -fsS -X POST "${GATEWAY_URL}/control/credentials" \
    -H "Authorization: Bearer ${CHAOS_ADMIN_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"service":"chaos-notify-tmp","scope":"checkout.service"}')
  kid=$(python3 -c 'import json,sys; d=json.loads(sys.stdin.read()); print(d.get("kid",""))' <<<"$cred_out")
  tmp_tok=$(python3 -c 'import json,sys; d=json.loads(sys.stdin.read()); print(d.get("token",""))' <<<"$cred_out")

  log "Terminating PostgreSQL LISTEN backends..."
  docker compose exec -T postgres psql -U "$PG_USER" -d "$PG_DB" -v ON_ERROR_STOP=1 -c \
    "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query ILIKE '%LISTEN%' AND pid <> pg_backend_pid();" >/dev/null

  if [ -n "$kid" ] && [ -n "$tmp_tok" ]; then
    log "Revoking temporary credential kid=$kid and polling for rejection within 30s..."
    curl -fsS -X DELETE "${GATEWAY_URL}/control/credentials/${kid}" \
      -H "Authorization: Bearer ${CHAOS_ADMIN_TOKEN}" >/dev/null

    local rejected=0
    for _ in $(seq 1 30); do
      local code
      code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "${GATEWAY_URL}/quotes" \
        -H "Authorization: Bearer ${tmp_tok}" -H "Content-Type: application/json" \
        -d '{"branch":"B00","channel":"app","lines":[{"sku":"c00-s0","qty":1}]}')
      if [ "$code" = "401" ] || [ "$code" = "403" ]; then
        rejected=1
        break
      fi
      sleep 1
    done
    if [ "$rejected" -ne 1 ]; then
      log "ERROR: revoked credential was not rejected within 30s"
      return 1
    fi
    log "Revoked credential rejected within 30s"
  fi

  log "Waiting up to 60s for replicas & gateway to recover readiness..."
  wait_ready "$GATEWAY_URL" 60
  check_invariants "scenario-4-drop-notify"
}

# Scenario 5: Restart PostgreSQL mid-transaction
scenario_5() {
  log "=== Scenario 5: Restart PostgreSQL mid-transaction ==="
  wait_ready "$GATEWAY_URL"
  go run ./harness/chaos load -gateway "$GATEWAY_URL" -token "$CHAOS_SVC_TOKEN" -customer-token "$CHAOS_CUSTOMER_TOKEN" \
    -rate "$LOAD_RATE" -duration 22s -redeem-pct 60 -refund-pct 30 -max-err-pct 20 &
  local load_pid=$!
  sleep 4
  log "Restarting postgres mid-transaction..."
  docker compose restart postgres
  wait_service_healthy postgres
  wait_ready "$GATEWAY_URL" 60
  wait "$load_pid"
  check_invariants "scenario-5-restart-postgres-mid-tx"
}

# Scenario 6: Lose write responses via harness/chaos/proxy
scenario_6() {
  log "=== Scenario 6: Lose write responses via chaos proxy ==="
  wait_ready "$GATEWAY_URL"
  if [ -n "${CHAOS_PROXY_CONTROL:-}" ] && [ -n "${CHAOS_PROXY_GATEWAY:-}" ]; then
    go run ./harness/chaos lost-response -gateway "$CHAOS_PROXY_GATEWAY" -proxy-control "$CHAOS_PROXY_CONTROL" \
      -token "$CHAOS_SVC_TOKEN" -customer-token "$CHAOS_CUSTOMER_TOKEN"
  else
    log "Starting local chaos proxy in front of gateway (${GATEWAY_URL#http://}) for lost-response verification..."
    local proxy_port=18081
    local ctrl_port=18082
    local upstream="${GATEWAY_URL#http://}"
    upstream="${upstream#https://}"
    upstream="${upstream%%/*}"
    go run ./harness/chaos/proxy -listen "127.0.0.1:${proxy_port}" -upstream "$upstream" -control "127.0.0.1:${ctrl_port}" &
    local proxy_pid=$!
    trap 'kill "$proxy_pid" >/dev/null 2>&1 || true' RETURN
    sleep 1
    go run ./harness/chaos lost-response -gateway "http://127.0.0.1:${proxy_port}" \
      -proxy-control "http://127.0.0.1:${ctrl_port}" \
      -token "$CHAOS_SVC_TOKEN" -customer-token "$CHAOS_CUSTOMER_TOKEN"
    kill "$proxy_pid" >/dev/null 2>&1 || true
    trap - RETURN
  fi
  check_invariants "scenario-6-lose-write-responses"
}

# Scenario 7: Over-limit principal
scenario_7() {
  log "=== Scenario 7: Over-limit principal ==="
  wait_ready "$GATEWAY_URL"
  go run ./harness/chaos over-limit -gateway "$GATEWAY_URL" \
    -noisy-token "$CHAOS_SVC_TOKEN" -quiet-token "$CHAOS_SVC_TOKEN_2" \
    -duration 10s -noisy-rate 2000 -quiet-rate 20
  check_invariants "scenario-7-over-limit-principal"
}

ensure_tokens

case "$SCENARIO" in
  all)
    scenario_1
    scenario_2
    scenario_3
    scenario_4
    scenario_5
    scenario_6
    scenario_7
    ;;
  1|kill-replica-mid-quote) scenario_1 ;;
  2|kill-replica-mid-prepare) scenario_2 ;;
  3|restart-gateway-activation) scenario_3 ;;
  4|drop-notify) scenario_4 ;;
  5|restart-postgres-mid-tx) scenario_5 ;;
  6|lose-write-responses) scenario_6 ;;
  7|over-limit-principal) scenario_7 ;;
  *)
    echo "Unknown scenario: $SCENARIO" >&2
    exit 2
    ;;
esac

log "All requested chaos scenarios completed."
