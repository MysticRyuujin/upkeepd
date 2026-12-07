#!/usr/bin/env bash
# Proves a backup can actually be restored, and that tenant isolation survives
# the round trip.
#
# The subtle failure this guards against: pg_dump and pg_restore can carry the
# row-level security policies while losing FORCE ROW LEVEL SECURITY. The
# restored instance then looks healthy and serves every household's data to
# every user. A backup that restores into a broken security posture is worse
# than no backup, because it is trusted.
set -euo pipefail

CONTAINER=${CONTAINER:-upkeepd-restore-test}
PORT=${PORT:-55441}
ADMIN_PASSWORD=restore-admin
APP_PASSWORD=restore-app
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

HOUSE_A=11111111-1111-1111-1111-111111111111
HOUSE_B=22222222-2222-2222-2222-222222222222

cleanup() { docker rm -f "$CONTAINER" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

docker run -d --name "$CONTAINER" \
    -e POSTGRES_PASSWORD="$ADMIN_PASSWORD" \
    -e UPKEEPD_DB_PASSWORD="$APP_PASSWORD" \
    -v "$ROOT/deploy/postgres/init:/docker-entrypoint-initdb.d:ro" \
    -p "$PORT:5432" \
    postgres:18-alpine >/dev/null

for _ in $(seq 1 60); do
    docker exec "$CONTAINER" psql -U postgres -d upkeepd -tAc \
        "SELECT 1 FROM pg_roles WHERE rolname='upkeepd'" 2>/dev/null | grep 1 >/dev/null && break
    sleep 1
done

export DATABASE_URL="postgres://upkeepd:${APP_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable"
export UPKEEPD_BASE_URL="https://restore-test.invalid"
UPKEEPD_DATA_DIR=$(mktemp -d)
export UPKEEPD_DATA_DIR
SHIM_DIR=$(mktemp -d)
trap 'rm -rf "$UPKEEPD_DATA_DIR" "$SHIM_DIR"; cleanup' EXIT

# The backup scripts call pg_dump and pg_restore. Rather than require the
# Postgres client on every machine that runs the test, proxy them into a
# container that mounts the working directories at identical paths, so the
# --file arguments in the real scripts resolve the same on both sides.
if ! command -v pg_dump >/dev/null 2>&1 || ! command -v psql >/dev/null 2>&1; then
    for tool in pg_dump pg_restore psql; do
        cat > "$SHIM_DIR/$tool" <<SHIM
#!/bin/sh
exec docker run --rm --network host -e PGPASSWORD \
    -v "\$TMPDIR_MOUNT:\$TMPDIR_MOUNT" \
    postgres:18-alpine $tool "\$@"
SHIM
        chmod +x "$SHIM_DIR/$tool"
    done
    export PATH="$SHIM_DIR:$PATH"
fi

cd "$ROOT"
go build -o "$UPKEEPD_DATA_DIR/upkeepd" ./cmd/upkeepd
"$UPKEEPD_DATA_DIR/upkeepd" migrate

run_sql() {
    docker exec -i -e PGPASSWORD="$APP_PASSWORD" "$CONTAINER" \
        psql -U upkeepd -h 127.0.0.1 -d upkeepd -v ON_ERROR_STOP=1 -tAq
}

# The instance secret is half the backup. Losing it makes every stored
# provider credential undecryptable, so the test must cover it too.
head -c 32 /dev/urandom | base64 > "$UPKEEPD_DATA_DIR/instance.key"
chmod 600 "$UPKEEPD_DATA_DIR/instance.key"
SECRET_BEFORE=$(cat "$UPKEEPD_DATA_DIR/instance.key")

echo "== seeding two households =="
run_sql <<SQL
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_A,$HOUSE_B';
INSERT INTO households (id, name) VALUES ('$HOUSE_A','House A'), ('$HOUSE_B','House B');
INSERT INTO task_categories (household_id, name) VALUES ('$HOUSE_A','Auto'), ('$HOUSE_B','Pets');
COMMIT;
SQL

BEFORE=$(run_sql <<SQL
SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname='public' AND c.relrowsecurity AND c.relforcerowsecurity;
SQL
)
echo "tables with FORCE row-level security before backup: $BEFORE"
if [ "$BEFORE" -lt 10 ]; then
    echo "FAIL: expected row-level security on the tenant tables" >&2
    exit 1
fi

echo "== backing up =="
BACKUP_DIR=$(mktemp -d)
export TMPDIR_MOUNT="$BACKUP_DIR"
UPKEEPD_ADMIN_DATABASE_URL="postgres://postgres:${ADMIN_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable" ./scripts/backup.sh "$BACKUP_DIR" >/dev/null
ARCHIVE=$(find "$BACKUP_DIR" -name '*.tar.gz' | head -1)

echo "== destroying data =="
run_sql <<SQL
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_A,$HOUSE_B';
DELETE FROM task_categories;
DELETE FROM households;
COMMIT;
SQL

echo "== restoring =="
export TMPDIR_MOUNT="/tmp"
UPKEEPD_ADMIN_DATABASE_URL="postgres://postgres:${ADMIN_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable" ./scripts/restore.sh "$ARCHIVE" >/dev/null 2>&1

echo "== verifying data came back =="
RESTORED=$(run_sql <<SQL
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_A,$HOUSE_B';
SELECT count(*) FROM task_categories;
COMMIT;
SQL
)
RESTORED=$(echo "$RESTORED" | tr -d '[:space:]')
if [ "$RESTORED" != "2" ]; then
    echo "FAIL: restored $RESTORED categories, want 2" >&2
    exit 1
fi
echo "categories restored: $RESTORED"

echo "== verifying isolation survived the restore =="
AFTER=$(run_sql <<SQL
SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname='public' AND c.relrowsecurity AND c.relforcerowsecurity;
SQL
)
echo "tables with FORCE row-level security after restore: $AFTER"
if [ "$AFTER" != "$BEFORE" ]; then
    echo "FAIL: row-level security was lost in the restore ($BEFORE -> $AFTER)." >&2
    echo "      A restored instance would serve every household's data." >&2
    exit 1
fi

LEAK=$(run_sql <<SQL
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_A';
SELECT count(*) FROM task_categories;
COMMIT;
SQL
)
LEAK=$(echo "$LEAK" | tr -d '[:space:]')
if [ "$LEAK" != "1" ]; then
    echo "FAIL: scoped to one household after restore, saw $LEAK rows, want 1" >&2
    exit 1
fi

echo "== verifying the instance secret round-tripped =="
rm -f "$UPKEEPD_DATA_DIR/instance.key"
UPKEEPD_ADMIN_DATABASE_URL="postgres://postgres:${ADMIN_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable" \
    ./scripts/restore.sh "$ARCHIVE" >/dev/null 2>&1
SECRET_AFTER=$(cat "$UPKEEPD_DATA_DIR/instance.key" 2>/dev/null || echo missing)
if [ "$SECRET_BEFORE" != "$SECRET_AFTER" ]; then
    echo "FAIL: instance secret did not survive the backup." >&2
    echo "      Every stored provider credential would be undecryptable." >&2
    exit 1
fi
PERM=$(stat -c '%a' "$UPKEEPD_DATA_DIR/instance.key")
if [ "$PERM" != "600" ]; then
    echo "FAIL: restored instance secret has mode $PERM, want 600" >&2
    exit 1
fi
echo "instance secret restored with mode $PERM"

echo "== verifying the admin password stays off the command line =="
STUB_DIR=$(mktemp -d)
for tool in pg_restore psql; do
    cat > "$STUB_DIR/$tool" <<STUB
#!/bin/sh
echo "\$*" >> "$STUB_DIR/args"
STUB
    chmod +x "$STUB_DIR/$tool"
done
PATH="$STUB_DIR:$PATH" \
    UPKEEPD_ADMIN_DATABASE_URL="postgres://postgres:${ADMIN_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable" \
    ./scripts/restore.sh "$ARCHIVE" >/dev/null 2>&1
if [ "$(wc -l < "$STUB_DIR/args")" -ne 2 ] || grep -q "$ADMIN_PASSWORD" "$STUB_DIR/args"; then
    echo "FAIL: restore.sh passed the admin password as an argument." >&2
    exit 1
fi
rm -rf "$STUB_DIR"

rm -rf "$BACKUP_DIR"
echo
echo "PASS: data, tenant isolation, and the instance secret all survived."
