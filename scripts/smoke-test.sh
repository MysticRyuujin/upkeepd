#!/usr/bin/env bash
# Exercises a running Upkeepd through its public API.
#
# Unlike the Go tests, this drives the deployed artefact: the built image, the
# compose stack, the reverse proxy if there is one. It is what catches the
# problems that only appear once packaged, such as a data volume the container
# cannot write to.
#
#   BASE=http://localhost:8080 ./scripts/smoke-test.sh
set -euo pipefail

BASE=${BASE:-http://localhost:8080}
API="$BASE/api/v1"
# The feed and the page hold live completion links, so every file this run
# writes stays in one private directory that goes when the run ends.
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
JAR="$TMP/cookies"

EMAIL="smoke-$(date +%s)-$RANDOM@example.invalid"
PASSWORD="a-long-enough-password"

# The administrator is appointed at startup now, not by registering first, so
# the administration section needs its credentials to run at all. Without them
# that section is skipped rather than failing: the rest is still worth running
# against an instance somebody else administers.
ADMIN_EMAIL=${UPKEEPD_ADMIN_EMAIL:-}
ADMIN_PASSWORD=${UPKEEPD_ADMIN_PASSWORD:-}

# Every state change carries the same-origin header a browser would send, since
# the API refuses cross-site writes.
call() {
    local method=$1 path=$2 body=${3:-}
    local args=(-sS -X "$method" -b "$JAR" -c "$JAR"
                -H "Sec-Fetch-Site: same-origin")
    if [ -n "$body" ]; then
        args+=(-H "Content-Type: application/json" -d "$body")
    fi
    curl "${args[@]}" "$API$path"
}

field() { uv run --no-project python -c "import sys,json;print(json.load(sys.stdin)$1)"; }

fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== health =="
curl -sSf "$BASE/healthz" >/dev/null || fail "healthz is not answering"
ready=$(curl -sSf "$BASE/readyz")
echo "$ready"
case "$ready" in
    *'"isolation":"ok"'*) ;;
    # Without this, every household can read every other household's data
    # while the instance looks perfectly healthy.
    *) fail "tenant isolation is not active" ;;
esac

echo "== register and sign in =="
call POST /auth/register \
    "{\"email\":\"$EMAIL\",\"display_name\":\"Smoke\",\"password\":\"$PASSWORD\"}" >/dev/null
call POST /auth/login "{\"email\":\"$EMAIL\",\"password\":\"$PASSWORD\"}" >/dev/null
whoami=$(call GET /me | field "['user']['email']")
[ "$whoami" = "$EMAIL" ] || fail "signed in as $whoami, want $EMAIL"
echo "signed in as $whoami"

echo "== create household =="
HH=$(call POST /households '{"name":"Smoke House","timezone":"America/Chicago"}' | field "['id']")
echo "household $HH"

echo "== seeded categories =="
cats=$(call GET "/households/$HH/task-categories" | uv run --no-project python -c 'import sys,json;print(len(json.load(sys.stdin)))')
[ "$cats" -ge 8 ] || fail "expected the default categories, got $cats"
echo "$cats categories seeded"

echo "== asset and meter =="
# An asset carries a type, not a free-text kind. Every household is seeded
# with the standard set, so this is a lookup rather than a create.
TYPE=$(call GET "/households/$HH/asset-types" \
    | uv run --no-project python -c 'import sys,json;print(next(t["id"] for t in json.load(sys.stdin) if t["name"]=="Vehicle"))')
ASSET=$(call POST "/households/$HH/assets" \
    "{\"name\":\"The truck\",\"asset_type_id\":\"$TYPE\"}" | field "['id']")
METER=$(call POST "/households/$HH/meters" \
    "{\"asset_id\":\"$ASSET\",\"name\":\"Odometer\",\"unit\":\"km\"}" | field "['id']")
call POST "/households/$HH/meters/$METER/readings" '{"value":40000}' >/dev/null
echo "asset $ASSET, meter $METER"

echo "== meter-based task: 5000 km or 180 days =="
call POST "/households/$HH/tasks" "$(cat <<JSON
{"title":"Oil change","asset_id":"$ASSET","schedule":{
  "kind":"meter","local_time":"09:00",
  "meter_conditions":[{"meter_id":"$METER","threshold":5000}],
  "meter_interval_days":180}}
JSON
)" >/dev/null

echo "== completion-anchored task =="
TASK=$(call POST "/households/$HH/tasks" \
    '{"title":"Change the filter","schedule":{"kind":"after_completion","local_time":"09:00","interval_days":90}}' \
    | field "['id']")

detail=$(call GET "/households/$HH/tasks/$TASK")
occs=$(echo "$detail" | uv run --no-project python -c 'import sys,json;print(len(json.load(sys.stdin)["occurrences"]))')
# A completion-anchored schedule cannot know its second occurrence, because
# that depends on when the first is actually done.
[ "$occs" = "1" ] || fail "projected $occs occurrences, want exactly 1"
OCC=$(echo "$detail" | field "['occurrences'][0]['id']")
echo "one occurrence projected, as expected"

echo "== complete, then replay =="
first=$(call POST "/households/$HH/occurrences/$OCC/complete" '{}')
echo "$first" | grep next_due >/dev/null || fail "completing produced no next occurrence"
again=$(call POST "/households/$HH/occurrences/$OCC/complete" '{}')
# A calendar link can be followed more than once, so this has to be harmless.
echo "$again" | grep '"already_complete":true' >/dev/null || fail "a replayed completion was not idempotent"
echo "completion is idempotent"

echo "== agenda =="
agenda=$(call GET "/households/$HH/agenda?days=365")
entries=$(echo "$agenda" | uv run --no-project python -c 'import sys,json;print(len(json.load(sys.stdin)))')
[ "$entries" -ge 1 ] || fail "agenda is empty"
echo "$entries agenda entries"

echo "== tenant isolation across accounts =="
OTHER="$TMP/other-cookies"
curl -sS -c "$OTHER" -b "$OTHER" -H "Sec-Fetch-Site: same-origin" \
    -H "Content-Type: application/json" \
    -d "{\"email\":\"other-$EMAIL\",\"display_name\":\"Other\",\"password\":\"$PASSWORD\"}" \
    "$API/auth/register" >/dev/null
curl -sS -c "$OTHER" -b "$OTHER" -H "Sec-Fetch-Site: same-origin" \
    -H "Content-Type: application/json" \
    -d "{\"email\":\"other-$EMAIL\",\"password\":\"$PASSWORD\"}" \
    "$API/auth/login" >/dev/null
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$OTHER" \
    -H "Sec-Fetch-Site: same-origin" "$API/households/$HH/tasks")
# 404 rather than 403: a distinct forbidden would confirm the id is real.
[ "$code" = "404" ] || fail "a stranger reading another household got $code, want 404"
echo "a stranger gets 404, not 403"

echo "== published feed =="
FEED=$(call POST "/households/$HH/feeds" \
    '{"name":"Smoke","scope":"household","visibility":"private"}' | field "['url']")
curl -sSf "$FEED" -o "$TMP/feed.ics"
events=$(grep -c 'BEGIN:VEVENT' "$TMP/feed.ics" || true)
[ "$events" -ge 1 ] || fail "the feed contains no events"
echo "$events events in the feed"

# iCalendar folds content lines at 75 octets, so anything reading a feed has to
# unfold first. newline='' keeps the CRLF that folding depends on.
TOKEN=$(uv run --no-project python -c "
import re, sys
body = open(sys.argv[1], newline='').read().replace('\r\n ', '')
m = re.search(r'/d/([A-Za-z0-9_-]+)', body)
print(m.group(1) if m else '')
" "$TMP/feed.ics")
[ -n "$TOKEN" ] || fail "the private feed carries no completion link"

echo "== completion link: GET must not complete =="
code=$(curl -sS -o "$TMP/page.html" -w '%{http_code}' "$BASE/d/$TOKEN")
[ "$code" = "200" ] || fail "GET on the completion link returned $code"
grep -q "Mark this done?" "$TMP/page.html" || fail "no confirmation page rendered"
# Follow it again the way a link scanner would. Still nothing may change.
curl -sS -o "$TMP/page2.html" "$BASE/d/$TOKEN"
grep -q "Already done" "$TMP/page2.html" && fail "a GET completed the occurrence"
echo "GET renders a confirmation and changes nothing"

echo "== completion link: POST completes, replay is harmless =="
curl -sS -H "Sec-Fetch-Site: same-origin" -X POST "$BASE/d/$TOKEN" \
    | grep "Done" >/dev/null || fail "POST did not complete the occurrence"
curl -sS -H "Sec-Fetch-Site: same-origin" -X POST "$BASE/d/$TOKEN" \
    | grep "Already done" >/dev/null || fail "a replayed completion was not idempotent"
echo "POST completes, replay says already done"

code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
    -H "Sec-Fetch-Site: cross-site" "$BASE/d/$TOKEN")
[ "$code" = "403" ] || fail "cross-site completion got $code, want 403"
echo "cross-site completion refused"

echo "== cross-site write is refused =="
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" \
    -H "Content-Type: application/json" -H "Sec-Fetch-Site: cross-site" \
    -d '{"name":"evil"}' "$API/households")
[ "$code" = "403" ] || fail "cross-site POST got $code, want 403"
echo "cross-site POST refused"

# The instance administrator surface. Everything below runs as the
# administrator, so it is last: signing in replaces the session in the jar.
if [ -n "$ADMIN_EMAIL" ] && [ -n "$ADMIN_PASSWORD" ]; then
    call POST /auth/login \
        "{\"email\":\"$ADMIN_EMAIL\",\"password\":\"$ADMIN_PASSWORD\"}" >/dev/null
    [ "$(call GET /me | field "['user']['is_admin']")" = "True" ] \
        || fail "UPKEEPD_ADMIN_EMAIL signed in but is not an administrator"

    echo "== household registry =="
    listed=$(call GET /admin/households | uv run --no-project python -c "
import sys, json
print(sum(1 for h in json.load(sys.stdin) if h['id'] == '$HH'))
")
    [ "$listed" = "1" ] || fail "the registry did not list the household this run made"
    echo "the registry lists it"

    echo "== a second household, orphaned =="
    ORPHAN=$(call POST /households '{"name":"Smoke Orphan","timezone":"UTC"}' | field "['id']")
    ME=$(call GET /me | field "['user']['id']")
    code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X DELETE \
        -H "Sec-Fetch-Site: same-origin" "$API/admin/households/$ORPHAN/members/$ME")
    # The only member is the only owner, so removal is refused. That guard is
    # what stops administration orphaning a household by accident.
    [ "$code" = "409" ] || fail "removing the last owner got $code, want 409"
    echo "the last owner cannot be removed"

    echo "== break glass =="
    # The smoke account owns both households, so it needs a household it is not
    # in. The stranger registered above has one only if it made one; instead
    # check the refusals, which do not need a second household.
    code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X POST \
        -H "Sec-Fetch-Site: same-origin" -H "Content-Type: application/json" \
        -d '{"reason":""}' "$API/admin/households/$ORPHAN/open")
    [ "$code" = "400" ] || fail "opening with no reason got $code, want 400"
    grant=$(call POST "/admin/households/$ORPHAN/open" '{"reason":"Smoke test"}')
    echo "$grant" | grep expires_at >/dev/null || fail "opening a household returned no expiry"
    echo "opening requires a reason and reports an expiry"

    echo "== the household can see it =="
    call GET "/households/$ORPHAN/audit" | grep 'admin.household.open' >/dev/null \
        || fail "the open is not in the household's own audit log"
    call GET "/households/$ORPHAN/audit" | grep 'Smoke test' >/dev/null \
        || fail "the reason is not recorded"
    echo "the open and its reason are in the household's own log"

    echo "== an API token cannot reach the registry =="
    # Admin scope, or the account list below is refused for the scope rather
    # than reaching the check this section is about.
    TOKEN=$(call POST /tokens \
        '{"name":"smoke","scopes":["read","write","admin"]}' | field "['token']")
    code=$(curl -sS -o /dev/null -w '%{http_code}' \
        -H "Authorization: Bearer $TOKEN" "$API/admin/accounts")
    [ "$code" = "200" ] || fail "the account list from a token got $code, want 200"
    code=$(curl -sS -o /dev/null -w '%{http_code}' \
        -H "Authorization: Bearer $TOKEN" "$API/admin/households")
    [ "$code" = "403" ] || fail "the registry from a token got $code, want 403"
    echo "accounts yes, households no"

    echo "== delete the household this section made =="
    code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X DELETE \
        -H "Sec-Fetch-Site: same-origin" \
        "$API/admin/households/$ORPHAN?confirm_name=Smoke%20Orphan")
    [ "$code" = "204" ] || fail "deleting through administration got $code, want 204"
    echo "deleted"
else
    echo "== instance administration: skipped, no UPKEEPD_ADMIN_EMAIL and password =="
fi

echo
echo "PASS: the deployed stack works end to end."
