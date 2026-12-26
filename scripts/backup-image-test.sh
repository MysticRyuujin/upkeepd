#!/usr/bin/env bash
# Drives the upkeepd-backup image: the schedule's first run, encryption, the
# upload, the rotation, a failed upload, and a restore from the remote copy.
# The scripts inside it have their own test, restore-test.sh.
set -euo pipefail

IMAGE=${IMAGE:-upkeepd-backup:test}
NAME=upkeepd-backup-test
export DOCKER_CLI_HINTS=false
PORT=${PORT:-55442}
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
WORK=$(mktemp -d)
VOLUMES=("$NAME-data" "$NAME-out" "$NAME-remote")

cleanup() {
    docker rm -fv "$NAME" "$NAME-db" >/dev/null 2>&1 || true
    docker volume rm -f "${VOLUMES[@]}" >/dev/null 2>&1 || true
    docker network rm "$NAME" >/dev/null 2>&1 || true
}
trap 'cleanup; rm -rf "$WORK"' EXIT
cleanup
fail() {
    echo "FAIL: $*" >&2
    docker logs "$NAME" 2>&1 | tail -20 >&2 || true
    exit 1
}

[ -n "${SKIP_BUILD:-}" ] || docker build -q -t "$IMAGE" -f "$ROOT/Dockerfile.backup" "$ROOT" >/dev/null
docker network create "$NAME" >/dev/null
docker run -d --name "$NAME-db" --network "$NAME" --network-alias db \
    -e POSTGRES_PASSWORD=backup-admin -e UPKEEPD_DB_PASSWORD=backup-app \
    -v "$ROOT/deploy/postgres/init:/docker-entrypoint-initdb.d:ro" \
    -p "127.0.0.1:$PORT:5432" postgres:18-alpine >/dev/null
for _ in $(seq 1 60); do
    docker exec "$NAME-db" psql -h 127.0.0.1 -U postgres -d upkeepd -tAc \
        "SELECT 1 FROM pg_roles WHERE rolname='upkeepd'" 2>/dev/null | grep 1 >/dev/null && break
    sleep 1
done

(cd "$ROOT" && go build -o "$WORK/upkeepd" ./cmd/upkeepd)
UPKEEPD_BASE_URL=https://backup-test.invalid UPKEEPD_DATA_DIR="$WORK" \
    DATABASE_URL="postgres://upkeepd:backup-app@127.0.0.1:$PORT/upkeepd?sslmode=disable" \
    "$WORK/upkeepd" migrate

docker run --rm --entrypoint age-keygen "$IMAGE" -pq > "$WORK/identity" 2>/dev/null
RECIPIENT=$(sed -n 's/^# public key: //p' "$WORK/identity")
[[ "$RECIPIENT" == age1pq1* ]] || fail "no post-quantum recipient from age-keygen"

MOUNTS=(-v "$NAME-data:/data" -v "$NAME-out:/backups" -v "$NAME-remote:/remote")
ENVIRONMENT=(-e PGPASSWORD=backup-admin
    -e UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres@db:5432/upkeepd
    -e UPKEEPD_BACKUP_KEEP_DAILY=2 -e UPKEEPD_BACKUP_KEEP_MONTHLY=2
    -e "UPKEEPD_BACKUP_AGE_RECIPIENTS=$RECIPIENT" -e UPKEEPD_BACKUP_REMOTE=/remote)
image() { docker run --rm --network "$NAME" "${MOUNTS[@]}" "${ENVIRONMENT[@]}" "$@"; }
shell() { docker run --rm -i "${MOUNTS[@]}" --entrypoint bash "$IMAGE" -euc "$1"; }
admin_sql() { docker exec "$NAME-db" psql -U postgres -d upkeepd -v ON_ERROR_STOP=1 -tAqc "$1"; }

shell 'cd /data; mkdir attachments avatars; echo photo > attachments/photo.txt
    head -c 32 /dev/urandom | base64 > instance.key; chown -R 65532:65532 .'
KEY=$(shell 'cat /data/instance.key')
admin_sql "INSERT INTO households (id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'Before')"

echo "== a remote without encryption is refused =="
if image -e UPKEEPD_BACKUP_AGE_RECIPIENTS= "$IMAGE" now >/dev/null 2>"$WORK/err"; then
    fail "an unencrypted upload was accepted"
fi
grep -q AGE_RECIPIENTS "$WORK/err" || fail "refused for another reason: $(cat "$WORK/err")"
[ -z "$(shell 'ls /backups /remote | grep upkeepd || true')" ] || fail "a refused run left an archive"

echo "== the service makes its first backup at once =="
# An hour that has not come yet today must not delay the first backup.
docker run -d --name "$NAME" --network "$NAME" "${MOUNTS[@]}" "${ENVIRONMENT[@]}" \
    -e UPKEEPD_BACKUP_HOUR=23 "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
    docker exec "$NAME" /opt/upkeepd/backup-service.sh healthy >/dev/null && break
    sleep 1
done
docker exec "$NAME" /opt/upkeepd/backup-service.sh healthy || fail "not healthy after the first backup"
FIRST=$(shell 'cd /remote; ls')
[[ "$FIRST" =~ ^upkeepd-[0-9TZ]+\.tar\.zst\.age$ ]] || fail "the remote holds: $FIRST"
shell "cmp /backups/$FIRST /remote/$FIRST; [ \$(head -c 21 /remote/$FIRST) = age-encryption.org/v1 ]" \
    || fail "the remote copy is not the encrypted archive"
docker exec "$NAME" /opt/upkeepd/backup-service.sh if-due
[ "$(shell 'ls /backups')" = "$FIRST" ] || fail "a second backup ran before it was due"
SECONDS=0
docker stop "$NAME" >/dev/null
[ "$SECONDS" -lt 8 ] || fail "the service ignored the stop signal"

echo "== the rotation is the same on both sides =="
# shellcheck disable=SC2016  # Expanded inside the container.
shell 'for stamp in 20200101 20200120 20200215 20200220 20200301 20200302; do
        archive=upkeepd-${stamp}T030000Z.tar.gz.age
        echo "$stamp" > "/backups/$archive"
        cp -p "/backups/$archive" "/remote/$archive"
    done
    echo mine > /remote/notes.txt; rm /backups/upkeepd-20200302*'
image "$IMAGE" now >/dev/null
# Two newest, and the first archive of the two newest months. The current
# month's first archive is also the older of the two newest.
WANT="$FIRST
upkeepd-20200301T030000Z.tar.gz.age"
[ "$(shell 'ls /backups | sort | head -n 2 | sort -r')" = "$WANT" ] || fail "local rotation kept: $(shell 'ls /backups')"
[ "$(shell 'ls /backups | wc -l')" = 3 ] || fail "local rotation kept: $(shell 'ls /backups')"
[ "$(shell 'ls /remote | grep -v notes')" = "$(shell 'ls /backups')" ] || fail "the remote rotation differs: $(shell 'ls /remote')"
shell 'test -f /remote/notes.txt' || fail "the rotation deleted a file that is not an archive"

echo "== a failed upload keeps the archive and is retried =="
shell 'rm /backups/upkeepd-2020*'
if image -e UPKEEPD_BACKUP_REMOTE=missing:remote "$IMAGE" now >/dev/null 2>&1; then
    fail "an upload to a remote that does not exist succeeded"
fi
if image "$IMAGE" healthy >/dev/null; then fail "healthy after a failed upload"; fi
LATEST=$(shell 'ls /backups | tail -n 1')
shell "test ! -e /remote/$LATEST" || fail "the failed upload reached the remote"
image "$IMAGE" if-due >/dev/null
[ "$(shell 'ls /backups | tail -n 1')" = "$LATEST" ] || fail "the retry made another archive"
shell "cmp /backups/$LATEST /remote/$LATEST" || fail "the retry did not upload the archive"
image "$IMAGE" healthy >/dev/null || fail "unhealthy after the retry"

echo "== a remote copy that differs fails the run and deletes nothing =="
shell "echo damaged > /remote/$LATEST"
if image "$IMAGE" now >/dev/null 2>&1; then fail "a damaged remote copy went unnoticed"; fi
PREVIOUS=$(shell 'ls /backups | tail -n 1')
[ "$PREVIOUS" != "$LATEST" ] || fail "the failed run replaced the previous archive"
shell "rm /remote/$LATEST"
image "$IMAGE" now >/dev/null
shell "cmp /backups/$PREVIOUS /remote/$PREVIOUS" || fail "the recovery changed the previous archive"
[ "$(shell 'ls /backups | tail -n 1')" != "$PREVIOUS" ] || fail "the recovery reused an archive name"

echo "== the remote copy restores =="
admin_sql "UPDATE households SET name = 'After'"
shell 'echo other > /data/attachments/photo.txt; head -c 32 /dev/urandom | base64 > /data/instance.key'
RESTORE=(-v "$WORK/identity:/identity:ro" -e UPKEEPD_DATA_OWNER=65532:65532)
if image "$IMAGE" restore "/remote/$LATEST" >/dev/null 2>&1; then fail "restored without the identity"; fi
LATEST=$(shell 'ls /remote | grep age | tail -n 1')
image "${RESTORE[@]}" "$IMAGE" restore "/remote/$LATEST" >/dev/null || fail "the restore failed"
[ "$(admin_sql 'SELECT name FROM households')" = Before ] || fail "the database was not restored"
[ "$(shell 'cat /data/instance.key')" = "$KEY" ] || fail "the instance key was not restored"
[ "$(shell 'cat /data/attachments/photo.txt')" = photo ] || fail "the attachment was not restored"
[ "$(shell 'stat -c %u /data/instance.key')" = 65532 ] || fail "the app cannot read the restored key"

echo
echo "PASS: scheduled, encrypted, rotated, uploaded, retried and restored."
