#!/usr/bin/env bash
# Runs the Go test suite against a throwaway Postgres.
#
# The container uses the same init script as the compose stack, so tests run as
# the non-superuser role that production uses. Running them as a superuser
# would silently disable row-level security and let isolation bugs pass.
set -euo pipefail

CONTAINER=${CONTAINER:-upkeepd-integration}
CALDAV_CONTAINER=${CALDAV_CONTAINER:-upkeepd-integration-caldav}
PORT=${PORT:-55440}
CALDAV_PORT=${CALDAV_PORT:-55441}
ADMIN_PASSWORD=integration-admin
APP_PASSWORD=integration-app
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

cleanup() {
    docker rm -fv "$CONTAINER" >/dev/null 2>&1 || true
    docker rm -fv "$CALDAV_CONTAINER" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

docker run -d --name "$CONTAINER" \
    -e POSTGRES_PASSWORD="$ADMIN_PASSWORD" \
    -e UPKEEPD_DB_PASSWORD="$APP_PASSWORD" \
    -v "$ROOT/deploy/postgres/init:/docker-entrypoint-initdb.d:ro" \
    -p "$PORT:5432" \
    postgres:18-alpine >/dev/null

echo "waiting for postgres..."
for _ in $(seq 1 60); do
    if docker exec "$CONTAINER" pg_isready -U postgres -d upkeepd -q 2>/dev/null; then
        break
    fi
    sleep 1
done
# pg_isready reports the server up before the init scripts finish, so confirm
# the role the tests need actually exists before running them.
for _ in $(seq 1 30); do
    if docker exec "$CONTAINER" psql -U postgres -d upkeepd -tAc \
        "SELECT 1 FROM pg_roles WHERE rolname='upkeepd'" 2>/dev/null | grep 1 >/dev/null; then
        break
    fi
    sleep 1
done

# A real CalDAV server. A stub proves the parsing; only a real server proves
# the requests are well formed, which is where CalDAV clients usually go wrong.
if docker run -d --name "$CALDAV_CONTAINER" \
    -p "$CALDAV_PORT:5232" \
    -v "$ROOT/deploy/radicale/config:/config/config:ro" \
    -v "$ROOT/deploy/radicale/users:/config/users:ro" \
    tomsquest/docker-radicale:latest >/dev/null 2>&1; then

    for _ in $(seq 1 40); do
        if curl -sf -o /dev/null -u upkeepd:upkeepd "http://127.0.0.1:$CALDAV_PORT/"; then
            break
        fi
        sleep 1
    done
    # Radicale has no calendars until one is created, so discovery would find
    # nothing to exercise.
    curl -sS -o /dev/null -u upkeepd:upkeepd -X MKCOL \
        -H 'Content-Type: application/xml' \
        --data '<?xml version="1.0" encoding="UTF-8" ?>
<create xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><set><prop>
<resourcetype><collection/><C:calendar/></resourcetype>
<displayname>Upkeepd</displayname>
<C:supported-calendar-component-set><C:comp name="VEVENT"/><C:comp name="VTODO"/></C:supported-calendar-component-set>
</prop></set></create>' \
        "http://127.0.0.1:$CALDAV_PORT/upkeepd/chores/" || true

    export TEST_CALDAV_URL="http://127.0.0.1:$CALDAV_PORT/"
    export TEST_CALDAV_USER=upkeepd
    export TEST_CALDAV_PASSWORD=upkeepd
else
    echo "note: could not start Radicale, CalDAV live tests will skip" >&2
fi

export TEST_DATABASE_URL="postgres://upkeepd:${APP_PASSWORD}@127.0.0.1:${PORT}/upkeepd?sslmode=disable"
cd "$ROOT"

# -p 1 runs one package at a time. Every package shares this one database, and
# the isolation tests deliberately weaken row-level security for a moment to
# prove the health check notices. Run in parallel, that weakening is visible to
# another package mid-test and fails it for no real reason.
go test -p 1 ./... "$@"
