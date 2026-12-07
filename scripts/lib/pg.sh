# shellcheck shell=bash
# Database helpers shared by backup.sh and restore.sh. Both set ADMIN_URL and
# APP_ROLE before calling them.

# A command line is readable by every user on the host through ps, so the
# password leaves ADMIN_URL and reaches libpq through the environment. The user
# info ends at the first @ before any path or query, so a URL with an @ only in
# its query keeps its form.
pg_split_password() {
    if [[ "$ADMIN_URL" =~ ^([a-zA-Z]+://[^:/@?#]*):([^@/?#]*)@(.*)$ ]]; then
        local encoded=${BASH_REMATCH[2]//\\/\\\\}
        PGPASSWORD=$(printf '%b' "${encoded//%/\\x}")
        export PGPASSWORD
        ADMIN_URL="${BASH_REMATCH[1]}@${BASH_REMATCH[3]}"
    fi
}

# Fails when a session other than this one is connected to the target database
# as the app role, and leaves the count in APP_CONNECTIONS. Exits when it cannot
# check. $1 names the caller; $2 is added to the message when the check fails.
pg_require_no_app_connections() {
    APP_CONNECTIONS=$(psql --dbname "$ADMIN_URL" -tAX -c \
        "SELECT count(*) FROM pg_stat_activity
         WHERE usename = '$APP_ROLE' AND datname = current_database()
           AND pid <> pg_backend_pid()" 2>/dev/null || echo "")
    if [ -z "$APP_CONNECTIONS" ]; then
        echo "$1: could not check for connections as \"$APP_ROLE\".$2" >&2
        exit 1
    fi
    [ "$APP_CONNECTIONS" -eq 0 ]
}
