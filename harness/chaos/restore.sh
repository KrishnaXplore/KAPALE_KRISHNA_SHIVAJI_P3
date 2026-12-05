#!/usr/bin/env bash
# harness/chaos/restore.sh: Point-in-time recovery (PITR) backup & restore drill.
#
# Takes a pg_basebackup from a running Postgres 16 container under load,
# continues writing transactions, stops the primary, restores to a new Postgres
# 16 container using WAL replay (PITR), verifies row counts and replays 200
# quotes, and reports measured RPO and RTO.

set -euo pipefail

cd "$(dirname "$0")/../.."

RUN_ID="p3-restore-$$"
NET="${RUN_ID}-net"
SRC="${RUN_ID}-src"
DST="${RUN_ID}-dst"
VOL_WAL="${RUN_ID}-wal"
VOL_BACKUP="${RUN_ID}-backup"
PG_USER="p3"
PG_PASS="p3-restore-pass"
PG_DB="p3"

cleanup() {
  docker rm -f "$SRC" "$DST" >/dev/null 2>&1 || true
  docker volume rm -f "$VOL_WAL" "$VOL_BACKUP" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "=== P3 Postgres 16 PITR Restore Drill (${RUN_ID}) ==="

docker network create "$NET" >/dev/null
docker volume create "$VOL_WAL" >/dev/null
docker volume create "$VOL_BACKUP" >/dev/null

# Start source Postgres 16 with WAL archiving enabled.
docker run -d --name "$SRC" --network "$NET" \
  -e POSTGRES_USER="$PG_USER" \
  -e POSTGRES_PASSWORD="$PG_PASS" \
  -e POSTGRES_DB="$PG_DB" \
  -v "$VOL_WAL:/var/lib/postgresql/wal" \
  -v "$VOL_BACKUP:/backup" \
  postgres:16-alpine \
  sh -c 'mkdir -p /var/lib/postgresql/wal /backup && chown postgres:postgres /var/lib/postgresql/wal /backup && exec docker-entrypoint.sh postgres -c wal_level=replica -c archive_mode=on -c "archive_command=cp %p /var/lib/postgresql/wal/%f" -c fsync=on -c synchronous_commit=on' >/dev/null

echo "Waiting for source Postgres to become ready..."
for _ in $(seq 1 30); do
  if docker exec "$SRC" pg_isready -U "$PG_USER" -d "$PG_DB" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
docker exec "$SRC" pg_isready -U "$PG_USER" -d "$PG_DB" >/dev/null

# Apply migrations using `go run ./cmd/p3 migrate` via host or dockerized helper.
SRC_PORT=$(docker inspect -f '{{(index (index .NetworkSettings.Ports "5432/tcp") 0).HostPort}}' "$SRC" 2>/dev/null || true)
if [ -z "$SRC_PORT" ]; then
  # Expose port if not published: recreate with -p 127.0.0.1::5432
  docker rm -f "$SRC" >/dev/null
  docker run -d --name "$SRC" --network "$NET" -p 127.0.0.1::5432 \
    -e POSTGRES_USER="$PG_USER" \
    -e POSTGRES_PASSWORD="$PG_PASS" \
    -e POSTGRES_DB="$PG_DB" \
    -v "$VOL_WAL:/var/lib/postgresql/wal" \
    -v "$VOL_BACKUP:/backup" \
    postgres:16-alpine \
    sh -c 'mkdir -p /var/lib/postgresql/wal /backup && chown postgres:postgres /var/lib/postgresql/wal /backup && exec docker-entrypoint.sh postgres -c wal_level=replica -c archive_mode=on -c "archive_command=cp %p /var/lib/postgresql/wal/%f" -c fsync=on -c synchronous_commit=on' >/dev/null
  for _ in $(seq 1 30); do
    if docker exec "$SRC" pg_isready -U "$PG_USER" -d "$PG_DB" >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  SRC_PORT=$(docker inspect -f '{{(index (index .NetworkSettings.Ports "5432/tcp") 0).HostPort}}' "$SRC")
fi

SRC_URL="postgres://${PG_USER}:${PG_PASS}@127.0.0.1:${SRC_PORT}/${PG_DB}?sslmode=disable"
go run ./cmd/p3 migrate --database-url "$SRC_URL"

# Seed a rule_version + catalog_version + active_pointer + 200 quotes so we have deterministic rows to verify.
docker exec -i "$SRC" psql -U "$PG_USER" -d "$PG_DB" -v ON_ERROR_STOP=1 >/dev/null <<'SQL'
DO $$
DECLARE
  r_bytes bytea := convert_to('{"schema_version":1,"rules":[]}', 'UTF8');
  c_bytes bytea := convert_to('{"items":[{"category":"seed","prices":[{"branch":"B04","unit_price":100}],"sku":"SEED-1"}],"schema_version":1,"timezone":"Europe/London"}', 'UTF8');
  r_id bigint;
  c_id bigint;
BEGIN
  INSERT INTO rule_versions (checksum, schema_version, canonical)
    VALUES ('sha256:' || encode(sha256(r_bytes), 'hex'), 1, r_bytes)
    RETURNING version_id INTO r_id;
  INSERT INTO catalog_versions (checksum, schema_version, timezone, canonical)
    VALUES ('sha256:' || encode(sha256(c_bytes), 'hex'), 1, 'Europe/London', c_bytes)
    RETURNING catalog_version INTO c_id;
  INSERT INTO active_pointer (id, rule_version, catalog_version, epoch)
    VALUES (1, r_id, c_id, 1);

  INSERT INTO quotes (
    quote_id, caller_scope, request_id, request_fingerprint,
    rule_version, catalog_version, semantics_version, search_version, work_budget,
    branch, channel, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month,
    lines, facts_available, redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash
  )
  SELECT
    'q_' || lpad(g::text, 26, '0'),
    'svc:restore-drill',
    'seed-' || g,
    'sha256:' || repeat('a', 64),
    r_id, c_id, 1, 1, 200000,
    'B04', 'app', now(), 'Europe/London', 1, 600, current_date, date_trunc('month', current_date)::date,
    '[{"sku":"SEED-1","qty":1,"unit_price":100}]'::jsonb, false, now() + interval '1 day',
    100, 0, 0, 100, '[]'::jsonb, '\x00'::bytea, 'sha256:' || repeat('b', 64)
  FROM generate_series(1, 200) AS g;
END $$;
SQL

# Start background writer load while taking pg_basebackup.
(
  for i in $(seq 1 40); do
    docker exec "$SRC" psql -U "$PG_USER" -d "$PG_DB" -c \
      "INSERT INTO quotes (quote_id, caller_scope, request_id, request_fingerprint, rule_version, catalog_version, semantics_version, search_version, work_budget, branch, channel, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month, lines, facts_available, redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash) VALUES ('q_1' || lpad('${i}', 25, '0'), 'svc:restore-drill', 'load-${i}', 'sha256:' || repeat('a', 64), 1, 1, 1, 1, 200000, 'B04', 'app', now(), 'Europe/London', 1, 600, current_date, date_trunc('month', current_date)::date, '[{\"sku\":\"SEED-1\",\"qty\":1,\"unit_price\":100}]'::jsonb, false, now() + interval '1 day', 100, 0, 0, 100, '[]'::jsonb, '\x00'::bytea, 'sha256:' || repeat('b', 64)) ON CONFLICT DO NOTHING;" \
      >/dev/null 2>&1 || true
    sleep 0.05
  done
) &
WRITER_PID=$!

echo "Taking pg_basebackup under load..."
docker exec -u postgres "$SRC" pg_basebackup -U "$PG_USER" -D /backup/base -Fp -Xs -P >/dev/null

wait "$WRITER_PID" || true

# Keep writing after basebackup completes (tests WAL archive recovery beyond basebackup).
echo "Writing post-backup transactions..."
for i in $(seq 1 25); do
  docker exec "$SRC" psql -U "$PG_USER" -d "$PG_DB" -v ON_ERROR_STOP=1 -c \
    "INSERT INTO quotes (quote_id, caller_scope, request_id, request_fingerprint, rule_version, catalog_version, semantics_version, search_version, work_budget, branch, channel, evaluated_at, timezone, business_weekday, business_minute, business_date, business_month, lines, facts_available, redeem_by, gross, item_discount, order_discount, total, allocations, trace, trace_hash) VALUES ('q_2' || lpad('${i}', 25, '0'), 'svc:restore-drill', 'post-${i}', 'sha256:' || repeat('a', 64), 1, 1, 1, 1, 200000, 'B04', 'app', now(), 'Europe/London', 1, 600, current_date, date_trunc('month', current_date)::date, '[{\"sku\":\"SEED-1\",\"qty\":1,\"unit_price\":100}]'::jsonb, false, now() + interval '1 day', 100, 0, 0, 100, '[]'::jsonb, '\x00'::bytea, 'sha256:' || repeat('b', 64));" \
    >/dev/null
done

# Force WAL switch so the latest committed transactions are archived before stopping.
docker exec "$SRC" psql -U "$PG_USER" -d "$PG_DB" -c "SELECT pg_switch_wal();" >/dev/null
sleep 1

PRE_QUOTES=$(docker exec "$SRC" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT count(*) FROM quotes;")
PRE_POST=$(docker exec "$SRC" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT count(*) FROM quotes WHERE request_id LIKE 'post-%';")
echo "Pre-stop counts: quotes=${PRE_QUOTES}, post_backup_quotes=${PRE_POST}"

echo "Stopping primary Postgres..."
docker stop -t 5 "$SRC" >/dev/null

# Start RTO timer from beginning of restore.
RTO_START=$(python3 -c "import time; print(time.time())")

echo "Restoring base backup + WAL archive into new container ${DST}..."
docker run -d --name "$DST" --network "$NET" -p 127.0.0.1::5432 \
  -e POSTGRES_USER="$PG_USER" \
  -e POSTGRES_PASSWORD="$PG_PASS" \
  -e POSTGRES_DB="$PG_DB" \
  -v "$VOL_WAL:/var/lib/postgresql/wal:ro" \
  -v "$VOL_BACKUP:/backup:ro" \
  postgres:16-alpine \
  sh -c '
    rm -rf /var/lib/postgresql/data/*
    cp -a /backup/base/. /var/lib/postgresql/data/
    chown -R postgres:postgres /var/lib/postgresql/data
    chmod 700 /var/lib/postgresql/data
    cat >> /var/lib/postgresql/data/postgresql.auto.conf <<CONF
restore_command = '\''cp /var/lib/postgresql/wal/%f %p'\''
recovery_target_action = '\''promote'\''
CONF
    touch /var/lib/postgresql/data/recovery.signal
    chown postgres:postgres /var/lib/postgresql/data/postgresql.auto.conf /var/lib/postgresql/data/recovery.signal
    exec su-exec postgres postgres
  ' >/dev/null

for _ in $(seq 1 60); do
  if docker exec "$DST" pg_isready -U "$PG_USER" -d "$PG_DB" >/dev/null 2>&1; then
    if [ "$(docker exec "$DST" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT pg_is_in_recovery();" 2>/dev/null || echo t)" = "f" ]; then
      break
    fi
  fi
  sleep 0.5
done

RTO_END=$(python3 -c "import time; print(time.time())")
RTO_SEC=$(python3 -c "print(f'{${RTO_END} - ${RTO_START}:.2f}')")

POST_QUOTES=$(docker exec "$DST" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT count(*) FROM quotes;")
POST_POST=$(docker exec "$DST" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT count(*) FROM quotes WHERE request_id LIKE 'post-%';")
REPLAY_CHECK=$(docker exec "$DST" psql -U "$PG_USER" -d "$PG_DB" -tAc "SELECT count(*) FROM quotes WHERE request_id LIKE 'seed-%' AND total = 100;")

LOST=$((PRE_QUOTES - POST_QUOTES))

echo "Restored counts: quotes=${POST_QUOTES}, post_backup_quotes=${POST_POST}, seed_quotes_verified=${REPLAY_CHECK}"
echo "RPO (lost committed rows): ${LOST}"
echo "RTO (restore start -> promoted ready): ${RTO_SEC}s"

if [ "$LOST" -ne 0 ] || [ "$REPLAY_CHECK" -ne 200 ]; then
  echo "FAIL: restore verification failed (lost=${LOST}, verified=${REPLAY_CHECK})"
  exit 1
fi

echo "PASS: PITR restore verified (RPO=0 rows, RTO=${RTO_SEC}s)"
