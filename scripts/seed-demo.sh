#!/usr/bin/env bash
# seed-demo.sh: bootstrap an admin credential, issue a service token, and
# publish a demo rule set + catalog through the gateway API (four-eyes ON).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  source .env
  set +a
fi

unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy
export no_proxy="127.0.0.1,localhost"
export NO_PROXY="127.0.0.1,localhost"
GW=${P3_GATEWAY_URL:-http://127.0.0.1:8080}
DB_URL="postgres://${POSTGRES_USER:-p3}:${POSTGRES_PASSWORD:-p3-dev-password}@postgres:5432/${POSTGRES_DB:-p3}?sslmode=disable"
curl() { command curl --noproxy '*' "$@"; }

# Wait for gateway /healthz
for _ in $(seq 1 30); do
  if curl -fsS "$GW/healthz" >/dev/null 2>&1; then break; fi
  sleep 1
done

# Bootstrap an initial empty v1 pair if active_pointer is empty so the API's
# first-activation invariant and catalog simulation have a baseline version.
docker compose exec -T postgres psql -U "${POSTGRES_USER:-p3}" -d "${POSTGRES_DB:-p3}" -v ON_ERROR_STOP=1 <<'SQL' >/dev/null
DO $$
DECLARE
  r_bytes bytea := convert_to('{"schema_version":1,"rules":[]}', 'UTF8');
  c_bytes bytea := convert_to('{"schema_version":1,"timezone":"Europe/London","items":[{"sku":"SEED-1","category":"seed","prices":[{"branch":"B1","unit_price":100}]}]}', 'UTF8');
  r_id bigint;
  c_id bigint;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM active_pointer WHERE id = 1) THEN
    INSERT INTO rule_versions (checksum, schema_version, canonical)
      VALUES ('sha256:' || encode(sha256(r_bytes), 'hex'), 1, r_bytes)
      RETURNING version_id INTO r_id;
    INSERT INTO catalog_versions (checksum, schema_version, timezone, canonical)
      VALUES ('sha256:e5c87b0544ecf4be6b63510b876940f5c770e3ecc4b8d005913fe75d19dee9f2', 1, 'Europe/London', c_bytes)
      RETURNING catalog_version INTO c_id;
    INSERT INTO active_pointer (id, rule_version, catalog_version, epoch)
      VALUES (1, r_id, c_id, 1);
  END IF;
END $$;
SQL

# Wait for gateway /readyz to pick up the initial baseline (≤ 6s poll)
for _ in $(seq 1 20); do
  if curl -fsS "$GW/readyz" >/dev/null 2>&1; then break; fi
  sleep 0.5
done

ADMIN_TOKEN=$(docker compose exec -T gateway /usr/local/bin/p3 credentials issue \
  --database-url "$DB_URL" --service "ops-admin-$(date +%s)" --scope role:admin | tr -d '\r' | awk '/^p3s_/{print $1; exit}')
[ -n "$ADMIN_TOKEN" ] || { echo "failed to issue admin token"; exit 1; }

RESP=$(command curl --noproxy '*' -sS -X POST "$GW/control/credentials" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"service":"till-b04","scopes":["role:checkout.service","branch:B04","channel:app","role:refund.any"],"ttl_hours":720}')
SERVICE_TOKEN=$(printf '%s' "$RESP" | python3 -c 'import sys,json; d=json.load(sys.stdin); print(d.get("token",""))')
if [ -z "$SERVICE_TOKEN" ]; then echo "create credential failed: $RESP"; exit 1; fi

EDITOR_JWT=$(P3_SSO_ISSUER="${P3_SSO_ISSUER:-p3-demo}" P3_SSO_AUDIENCE="${P3_SSO_AUDIENCE:-p3-control}" go run ./cmd/p3 token --kind sso --key .secrets/demo1.key --sub editor1 --roles marketing.editor)
PUB_JWT=$(P3_SSO_ISSUER="${P3_SSO_ISSUER:-p3-demo}" P3_SSO_AUDIENCE="${P3_SSO_AUDIENCE:-p3-control}" go run ./cmd/p3 token --kind sso --key .secrets/demo1.key --sub publisher1 --roles marketing.publisher)

publish_doc() {
  local kind="$1" file="$2" key="$3"
  local draft_id
  draft_id=$(python3 -c 'import sys,json; print(json.dumps({"kind":sys.argv[1],"document":json.load(open(sys.argv[2]))}))' "$kind" "$file" \
    | curl -fsS -X POST "$GW/control/drafts" -H "Authorization: Bearer $EDITOR_JWT" -H "Content-Type: application/json" -d @- \
    | python3 -c 'import sys,json; print(json.load(sys.stdin)["draft_id"])')
  local val_out
  val_out=$(curl -sS -w "\n%{http_code}" -X POST "$GW/control/drafts/$draft_id/validate" -H "Authorization: Bearer $EDITOR_JWT")
  if [ "$(echo "$val_out" | tail -1)" != "200" ]; then echo "validate $kind failed: $val_out"; exit 1; fi
  local sim_out
  sim_out=$(curl -sS -w "\n%{http_code}" -X POST "$GW/control/drafts/$draft_id/simulate" -H "Authorization: Bearer $EDITOR_JWT" -H "Content-Type: application/json" -d '{}')
  echo "simulate $kind: $(echo "$sim_out" | tail -1)"
  if [ "$(echo "$sim_out" | tail -1)" != "200" ]; then echo "$sim_out"; exit 1; fi
  local pub_out
  pub_out=$(curl -sS -w "\n%{http_code}" -X POST "$GW/control/drafts/$draft_id/publish" -H "Authorization: Bearer $PUB_JWT" -H "Idempotency-Key: $key")
  echo "publish $kind: $(echo "$pub_out" | tail -1)"
  if [ "$(echo "$pub_out" | tail -1)" != "200" ]; then echo "$pub_out"; exit 1; fi
}

publish_doc rules internal/rules/testdata/spend-x-get-gift.json "seed-rules-$(date +%s)"
sleep 6
publish_doc catalog docs/schema/catalog/examples/menu.json "seed-cat-$(date +%s)"

# Wait for gateway /readyz to turn 200
for _ in $(seq 1 30); do
  if curl -fsS "$GW/readyz" >/dev/null 2>&1; then break; fi
  sleep 0.5
done

echo "$SERVICE_TOKEN" > .secrets/service.token
chmod 600 .secrets/service.token
echo "Demo stack ready and quotable (service token saved to .secrets/service.token)."
