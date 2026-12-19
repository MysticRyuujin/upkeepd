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
HOUSE_C=33333333-3333-3333-3333-333333333333

cleanup() { docker rm -f "$CONTAINER" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

docker run -d --name "$CONTAINER" \
    -e POSTGRES_PASSWORD="$ADMIN_PASSWORD" \
    -e UPKEEPD_DB_PASSWORD="$APP_PASSWORD" \
    -v "$ROOT/deploy/postgres/init:/docker-entrypoint-initdb.d:ro" \
    -p "127.0.0.1:$PORT:5432" \
    postgres:18-alpine >/dev/null

for _ in $(seq 1 60); do
    docker exec "$CONTAINER" psql -U postgres -d upkeepd -tAc \
        "SELECT 1 FROM pg_roles WHERE rolname='upkeepd'" 2>/dev/null | grep 1 >/dev/null && break
    sleep 1
done

ADMIN_URL="postgres://postgres:${ADMIN_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable"
export DATABASE_URL="postgres://upkeepd:${APP_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable"
export UPKEEPD_BASE_URL="https://restore-test.invalid"
WORK=$(mktemp -d)
export UPKEEPD_DATA_DIR="$WORK/data"
DATA=$UPKEEPD_DATA_DIR
SHIM_DIR="$WORK/shim"
mkdir -p "$DATA" "$SHIM_DIR"
trap 'rm -rf "$WORK"; cleanup' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
mode() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }

# The backup scripts call pg_dump and pg_restore. Rather than require the
# Postgres client on every machine that runs the test, proxy them into a
# container that mounts the temporary directory at the same path, so the
# --file arguments in the real scripts resolve the same on both sides. The
# mount is WORK's parent, which also holds the scripts' own temporary files.
# It runs as the caller, so the files it writes stay removable.
if ! command -v pg_dump >/dev/null 2>&1 || ! command -v psql >/dev/null 2>&1; then
    for tool in pg_dump pg_restore psql; do
        cat > "$SHIM_DIR/$tool" <<SHIM
#!/bin/sh
exec docker run --rm -i --network host --user "$(id -u):$(id -g)" -e PGPASSWORD \
    -v "$(dirname "$WORK"):$(dirname "$WORK")" \
    postgres:18-alpine $tool "\$@"
SHIM
        chmod +x "$SHIM_DIR/$tool"
    done
    export PATH="$SHIM_DIR:$PATH"
fi

cd "$ROOT"
go build -o "$WORK/upkeepd" ./cmd/upkeepd
"$WORK/upkeepd" migrate

run_sql() {
    docker exec -i -e PGPASSWORD="$APP_PASSWORD" "$CONTAINER" \
        psql -U upkeepd -h 127.0.0.1 -d upkeepd -v ON_ERROR_STOP=1 -tAq
}

restore() {
    UPKEEPD_ADMIN_DATABASE_URL="$ADMIN_URL" ./scripts/restore.sh "$@"
}

# The instance secret is half the backup. Losing it makes every stored
# provider credential undecryptable, so the test must cover it too.
head -c 32 /dev/urandom | base64 > "$DATA/instance.key"
chmod 600 "$DATA/instance.key"
SECRET_BEFORE=$(cat "$DATA/instance.key")
mkdir -p "$DATA/attachments/$HOUSE_A" "$DATA/avatars"
echo "archived" > "$DATA/attachments/$HOUSE_A/receipt.txt"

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
    fail "expected row-level security on the tenant tables"
fi

BACKUP_DIR="$WORK/backups"

echo "== a wrong data directory fails the backup =="
if UPKEEPD_DATA_DIR="$WORK/missing" UPKEEPD_ADMIN_DATABASE_URL="$ADMIN_URL" \
    ./scripts/backup.sh "$BACKUP_DIR" >/dev/null 2>&1; then
    fail "backup.sh succeeded without the instance key or uploads"
fi
if [ -e "$BACKUP_DIR" ] && [ -n "$(ls -A "$BACKUP_DIR")" ]; then
    fail "backup.sh left files in $BACKUP_DIR after it failed"
fi
BAD_DATA="$WORK/bad-key-data"
mkdir -p "$BAD_DATA/attachments" "$BAD_DATA/avatars"
# Upkeepd does not skip a space inside the base64, only at the ends.
GOOD_KEY=$(head -c 32 /dev/urandom | base64)
for bad_key in key "${GOOD_KEY:0:20} ${GOOD_KEY:20}"; do
    printf '%s\n' "$bad_key" > "$BAD_DATA/instance.key"
    if UPKEEPD_DATA_DIR="$BAD_DATA" UPKEEPD_ADMIN_DATABASE_URL="$ADMIN_URL" \
        ./scripts/backup.sh "$BACKUP_DIR" >/dev/null 2>&1; then
        fail "backup.sh succeeded with the instance key \"$bad_key\""
    fi
    if [ -e "$BACKUP_DIR" ] && [ -n "$(ls -A "$BACKUP_DIR")" ]; then
        fail "backup.sh left files in $BACKUP_DIR after it refused the key"
    fi
done
echo "refused, nothing published"

echo "== backing up =="
UPKEEPD_ADMIN_DATABASE_URL="$ADMIN_URL" ./scripts/backup.sh "$BACKUP_DIR" >/dev/null
ARCHIVE=$(find "$BACKUP_DIR" -name '*.tar.zst' | head -1)
[ -n "$ARCHIVE" ] || fail "backup.sh published no archive"
[ "$(find "$BACKUP_DIR" -mindepth 1 | wc -l)" -eq 1 ] || fail "backup.sh left its staging behind"

echo "== replacing the data =="
run_sql <<SQL
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_A,$HOUSE_B,$HOUSE_C';
DELETE FROM task_categories;
DELETE FROM households;
INSERT INTO households (id, name) VALUES ('$HOUSE_C','House C');
COMMIT;
SQL
head -c 32 /dev/urandom | base64 > "$DATA/instance.key"
SECRET_CURRENT=$(cat "$DATA/instance.key")
rm "$DATA/attachments/$HOUSE_A/receipt.txt"
echo "current" > "$DATA/attachments/$HOUSE_A/current.txt"

house_c_rows() {
    run_sql <<SQL | tr -d '[:space:]'
BEGIN;
SET LOCAL upkeepd.household_ids = '$HOUSE_C';
SELECT count(*) FROM households WHERE id = '$HOUSE_C';
COMMIT;
SQL
}

expect_unchanged() {
    [ "$(cat "$DATA/instance.key")" = "$SECRET_CURRENT" ] || fail "$1 changed the instance secret"
    [ -f "$DATA/attachments/$HOUSE_A/current.txt" ] || fail "$1 removed the current attachment"
    [ ! -e "$DATA/attachments/$HOUSE_A/receipt.txt" ] || fail "$1 put the archived attachment in place"
    [ "$(house_c_rows)" = "1" ] || fail "$1 changed the database"
    [ -z "$(find "$DATA" -maxdepth 1 -name '.*restore-*')" ] || fail "$1 left staging behind"
}

STUB_DIR="$WORK/stubs"
mkdir -p "$STUB_DIR"

echo "== a failed pg_restore changes nothing =="
cat > "$STUB_DIR/pg_restore" <<'STUB'
#!/bin/sh
# Only the restore itself (--clean) fails. Saving the current database runs
# pg_restore too, and that call goes to the real one.
case " $* " in *" --clean "*) ;; *) PATH=${PATH#*:} exec pg_restore "$@" ;; esac
exit 1
STUB
chmod +x "$STUB_DIR/pg_restore"
if PATH="$STUB_DIR:$PATH" restore "$ARCHIVE" >/dev/null 2>&1; then
    fail "restore.sh succeeded although pg_restore failed"
fi
expect_unchanged "a failed pg_restore"
echo "files, key and database unchanged"

echo "== a failure while the SQL runs changes nothing =="
cat > "$STUB_DIR/pg_restore" <<'STUB'
#!/bin/sh
case " $* " in *" --clean "*) ;; *) PATH=${PATH#*:} exec pg_restore "$@" ;; esac
while [ $# -gt 0 ]; do
    [ "$1" = --file ] && out=$2
    shift
done
echo 'CREATE TABLE public.restore_probe (); SELECT 1/0;' > "$out"
STUB
if PATH="$STUB_DIR:$PATH" restore "$ARCHIVE" >/dev/null 2>&1; then
    fail "restore.sh succeeded although its SQL failed"
fi
expect_unchanged "a failed SQL run"
PROBE=$(docker exec "$CONTAINER" psql -U postgres -d upkeepd -tAc \
    "SELECT count(*) FROM pg_class WHERE relname = 'restore_probe'")
[ "$PROBE" = "0" ] || fail "a failed SQL run committed part of the restore"
echo "rolled back, files, key and database unchanged"
rm "$STUB_DIR/pg_restore"

echo "== another schema is refused before anything changes =="
admin_sql() {
    docker exec "$CONTAINER" psql -U postgres -d upkeepd -v ON_ERROR_STOP=1 -qc "$1"
}
admin_sql "CREATE SCHEMA other; CREATE TABLE other.kept (id int);"
if restore "$ARCHIVE" >/dev/null 2>"$WORK/schema.err"; then
    fail "restore.sh accepted a database with another schema"
fi
grep -q "1 schema(s) besides public" "$WORK/schema.err" || fail "refused for another reason: $(cat "$WORK/schema.err")"
expect_unchanged "a database with another schema"
UPKEEPD_ADMIN_DATABASE_URL="$ADMIN_URL" UPKEEPD_DATA_DIR="$DATA" \
    ./scripts/backup.sh "$WORK/other-backups" >/dev/null
admin_sql "DROP SCHEMA other CASCADE;"
OTHER_ARCHIVE=$(find "$WORK/other-backups" -name '*.tar.zst' | head -1)
[ -n "$OTHER_ARCHIVE" ] || fail "backup.sh published no archive of the database with another schema"
if restore "$OTHER_ARCHIVE" >/dev/null 2>"$WORK/schema.err"; then
    fail "restore.sh accepted an archive with another schema"
fi
grep -q "archive has 1\." "$WORK/schema.err" || fail "refused for another reason: $(cat "$WORK/schema.err")"
expect_unchanged "an archive with another schema"
echo "refused, files, key and database unchanged"

# repack <name> <command run in the unpacked backup directory>
repack() {
    local dir="$WORK/repack-$1" name
    mkdir -p "$dir"
    zstd -dqc "$ARCHIVE" | tar -xf - -C "$dir"
    name=$(basename "$(find "$dir" -maxdepth 1 -name 'upkeepd-*')")
    (cd "$dir/$name" && eval "$2")
    tar -czf "$WORK/$1.tar.gz" -C "$dir" "$name"
}

echo "== an archive with an unusable key is refused before anything changes =="
repack bad-key 'echo key > instance.key'
if restore "$WORK/bad-key.tar.gz" >/dev/null 2>"$WORK/key.err"; then
    fail "restore.sh accepted an instance key that is not 32 bytes of base64"
fi
grep -q "not a valid instance key" "$WORK/key.err" || fail "refused for another reason: $(cat "$WORK/key.err")"
expect_unchanged "an archive with an unusable key"
repack no-key 'rm instance.key'
if restore "$WORK/no-key.tar.gz" >/dev/null 2>"$WORK/key.err"; then
    fail "restore.sh accepted an archive without a key and kept the current one"
fi
grep -q "UPKEEPD_INSTANCE_KEY" "$WORK/key.err" || fail "refused for another reason: $(cat "$WORK/key.err")"
expect_unchanged "an archive without a key"
echo "refused, files, key and database unchanged"

echo "== restoring =="
restore "$ARCHIVE" >/dev/null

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
    fail "restored $RESTORED categories, want 2"
fi
echo "categories restored: $RESTORED"
[ "$(house_c_rows)" = "0" ] || fail "the household made after the backup survived the restore"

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
    fail "scoped to one household after restore, saw $LEAK rows, want 1"
fi

echo "== verifying the files and the state from before the restore =="
[ "$(cat "$DATA/attachments/$HOUSE_A/receipt.txt" 2>/dev/null)" = "archived" ] \
    || fail "the archived attachment is not in place"
[ ! -e "$DATA/attachments/$HOUSE_A/current.txt" ] || fail "the replaced attachment is still live"
SAVED=$(find "$DATA" -maxdepth 1 -name '.pre-restore-*' | head -1)
[ -n "$SAVED" ] || fail "no .pre-restore directory"
[ -f "$SAVED/attachments/$HOUSE_A/current.txt" ] || fail "the replaced attachment was not kept"
[ "$(cat "$SAVED/instance.key")" = "$SECRET_CURRENT" ] || fail "the replaced instance secret was not kept"
[ -s "$SAVED/upkeepd.dump" ] || fail "no dump of the replaced database"
[ -f "$SAVED/RECOVERY.txt" ] || fail "no recovery steps"
if grep -qF "$ADMIN_PASSWORD" "$SAVED/RECOVERY.txt" "$SAVED/rollback.sh" "$SAVED/finish.sh"; then
    fail "the recovery files hold the admin password"
fi
[ -z "$(find "$DATA" -maxdepth 1 -name '.restore-*')" ] || fail "staging left behind"
echo "archived files in place, previous state in $(basename "$SAVED")"

echo "== rollback puts back the state from before the restore =="
PGPASSWORD="$ADMIN_PASSWORD" "$SAVED/rollback.sh" >/dev/null || fail "rollback.sh failed"
[ "$(house_c_rows)" = "1" ] || fail "rollback did not put back the database"
[ -f "$DATA/attachments/$HOUSE_A/current.txt" ] || fail "rollback did not put back the attachment"
[ ! -e "$DATA/attachments/$HOUSE_A/receipt.txt" ] || fail "rollback left the archived attachment"
[ "$(cat "$DATA/instance.key")" = "$SECRET_CURRENT" ] || fail "rollback did not put back the instance secret"
rm -rf "$SAVED"
restore "$ARCHIVE" >/dev/null
echo "database, files and key put back, then restored again"

echo "== verifying the instance secret round-tripped =="
[ "$(cat "$DATA/instance.key")" = "$SECRET_BEFORE" ] || fail "the archived instance secret is not in place"
rm -f "$DATA/instance.key"
restore "$ARCHIVE" >/dev/null
SECRET_AFTER=$(cat "$DATA/instance.key" 2>/dev/null || echo missing)
if [ "$SECRET_BEFORE" != "$SECRET_AFTER" ]; then
    echo "FAIL: instance secret did not survive the backup." >&2
    echo "      Every stored provider credential would be undecryptable." >&2
    exit 1
fi
PERM=$(mode "$DATA/instance.key")
if [ "$PERM" != "600" ]; then
    fail "restored instance secret has mode $PERM, want 600"
fi
echo "instance secret restored with mode $PERM"

echo "== an archive without avatars keeps the current ones =="
OLD="$WORK/old"
mkdir -p "$OLD"
zstd -dqc "$ARCHIVE" | tar -xf - -C "$OLD"
OLD_NAME=$(basename "$(find "$OLD" -maxdepth 1 -name 'upkeepd-*')")
rm -rf "${OLD:?}/$OLD_NAME/avatars"
tar -czf "$WORK/old.tar.gz" -C "$OLD" "$OLD_NAME"
echo "current" > "$DATA/avatars/current.png"
if ! restore "$WORK/old.tar.gz" >/dev/null 2>"$WORK/old.err"; then
    cat "$WORK/old.err" >&2
    fail "an archive without avatars did not restore"
fi
[ -f "$DATA/avatars/current.png" ] || fail "the current avatars were not kept"
grep -q "no avatars" "$WORK/old.err" || fail "no warning about the missing avatars"
echo "restored, current avatars kept, warned"

echo "== an archive without a key restores with the key that is named =="
head -c 32 /dev/urandom | base64 > "$WORK/named.key"
if ! UPKEEPD_INSTANCE_KEY="$WORK/named.key" restore "$WORK/no-key.tar.gz" >/dev/null 2>"$WORK/key.err"; then
    cat "$WORK/key.err" >&2
    fail "an archive without a key did not restore with UPKEEPD_INSTANCE_KEY"
fi
[ "$(cat "$DATA/instance.key")" = "$(cat "$WORK/named.key")" ] || fail "the named key is not in place"
[ "$(mode "$DATA/instance.key")" = 600 ] || fail "the named key was restored with mode $(mode "$DATA/instance.key")"
echo "restored with the named key"

echo "== rollback over an empty database leaves it empty =="
admin_sql "DROP SCHEMA public CASCADE; CREATE SCHEMA public AUTHORIZATION upkeepd;"
rm -f "$DATA/instance.key"
rm -rf "$DATA"/.pre-restore-*
restore "$ARCHIVE" >/dev/null
[ -f "$DATA/instance.key" ] || fail "the restore put no instance secret in place"
SAVED=$(find "$DATA" -maxdepth 1 -name '.pre-restore-*' | head -1)
PGPASSWORD="$ADMIN_PASSWORD" "$SAVED/rollback.sh" >/dev/null \
    || fail "rollback.sh failed over an empty database"
TABLES=$(docker exec "$CONTAINER" psql -U postgres -d upkeepd -tAc \
    "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'")
[ "$TABLES" = "0" ] || fail "rollback left $TABLES restored tables"
[ ! -e "$DATA/instance.key" ] || fail "rollback left the restored instance secret"
echo "database empty and no instance secret, as before the restore"

echo "== verifying the admin password stays off the command line =="
ARG_DATA="$WORK/args-data"
mkdir -p "$ARG_DATA/attachments" "$ARG_DATA/avatars"
head -c 32 /dev/urandom | base64 > "$ARG_DATA/instance.key"
for tool in pg_dump pg_restore psql; do
    cat > "$STUB_DIR/$tool" <<STUB
#!/bin/sh
# One line per call, though the SQL in an argument spans several.
echo "\$*" | tr '\n' ' ' >> "$STUB_DIR/args"
echo >> "$STUB_DIR/args"
echo "\${PGPASSWORD-unset}" >> "$STUB_DIR/passwords"
echo 0
STUB
    chmod +x "$STUB_DIR/$tool"
done
RUN=0
# check_args <url> <password libpq must get, or unset> <url left on the command line>
check_args() {
    local url=$1 password=$2 sanitized=$3 script target calls dbnames
    for script in backup.sh restore.sh; do
        RUN=$((RUN + 1))
        if [ "$script" = backup.sh ]; then
            target="$WORK/args-out-$RUN" calls=2 dbnames=2
        else
            target=$ARCHIVE calls=7 dbnames=4
        fi
        : > "$STUB_DIR/args"
        : > "$STUB_DIR/passwords"
        env -u PGPASSWORD PATH="$STUB_DIR:$PATH" UPKEEPD_DATA_DIR="$ARG_DATA" \
            UPKEEPD_ADMIN_DATABASE_URL="$url" "./scripts/$script" "$target" >/dev/null 2>&1 \
            || fail "$script failed with the URL $url"
        [ "$(wc -l < "$STUB_DIR/args")" -eq "$calls" ] \
            || fail "$script made $(wc -l < "$STUB_DIR/args") client calls, want $calls"
        [ "$(grep -cF -- "--dbname $sanitized" "$STUB_DIR/args")" -eq "$dbnames" ] \
            || fail "$script did not pass $sanitized as --dbname"
        if [ "$password" != unset ] && grep -qF "$password" "$STUB_DIR/args"; then
            fail "$script passed the admin password as an argument"
        fi
        if [ "$url" != "$sanitized" ] && grep -qF "$url" "$STUB_DIR/args"; then
            fail "$script passed the URL with its password as an argument"
        fi
        if [ "$(sort -u "$STUB_DIR/passwords")" != "$password" ]; then
            fail "$script gave libpq the password $(sort -u "$STUB_DIR/passwords" | tr '\n' ' '), want $password"
        fi
    done
}
check_args "$ADMIN_URL" "$ADMIN_PASSWORD" \
    "postgres://postgres@127.0.0.1:${PORT}/upkeepd?sslmode=disable"
check_args "postgres://postgres:p%40ss%3Aw%2Fd@127.0.0.1:${PORT}/upkeepd" "p@ss:w/d" \
    "postgres://postgres@127.0.0.1:${PORT}/upkeepd"
check_args "postgres://postgres@127.0.0.1:${PORT}/upkeepd" unset \
    "postgres://postgres@127.0.0.1:${PORT}/upkeepd"
check_args "postgres://h:5432/db?user=a@b" unset "postgres://h:5432/db?user=a@b"
check_args "postgres://h:5432/db?application_name=x%20password%3Dy" unset \
    "postgres://h:5432/db?application_name=x%20password%3Dy"
for url in "postgres://postgres@127.0.0.1:${PORT}/upkeepd?sslmode=disable&password=query-secret" \
    "postgres://postgres@127.0.0.1:${PORT}/upkeepd?%70assword=query-secret" \
    "host=127.0.0.1 port=${PORT} dbname=upkeepd password=query-secret"; do
    for script in backup.sh restore.sh; do
        RUN=$((RUN + 1))
        : > "$STUB_DIR/args"
        if env -u PGPASSWORD PATH="$STUB_DIR:$PATH" UPKEEPD_DATA_DIR="$ARG_DATA" \
            UPKEEPD_ADMIN_DATABASE_URL="$url" "./scripts/$script" "$WORK/args-out-$RUN" \
            >/dev/null 2>"$WORK/query.err"; then
            fail "$script accepted a password parameter in $url"
        fi
        grep -q "password parameter" "$WORK/query.err" || fail "$script refused $url for another reason: $(cat "$WORK/query.err")"
        [ ! -s "$STUB_DIR/args" ] || fail "$script started a client before it refused $url"
    done
done
echo "both scripts keep the password in the environment"

echo
echo "PASS: data, tenant isolation, files, and the instance secret all survived."
