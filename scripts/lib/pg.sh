# shellcheck shell=bash
# Helpers shared by backup.sh and restore.sh. Both set ADMIN_URL and APP_ROLE
# before calling the database helpers.

# A command line is readable by every user on the host through ps, so the
# password leaves ADMIN_URL and reaches libpq through the environment. The user
# info ends at the first @ before any path or query, so a URL with an @ only in
# its query keeps its form. $1 names the caller.
pg_split_password() {
    if [[ "$ADMIN_URL" =~ ^([a-zA-Z]+://[^:/@?#]*):([^@/?#]*)@(.*)$ ]]; then
        local encoded=${BASH_REMATCH[2]//\\/\\\\}
        PGPASSWORD=$(printf '%b' "${encoded//%/\\x}")
        export PGPASSWORD
        ADMIN_URL="${BASH_REMATCH[1]}@${BASH_REMATCH[3]}"
    fi
    # libpq also reads a password parameter. That copy would stay on every
    # command line and in RECOVERY.txt.
    if pg_has_password_param; then
        echo "$1: UPKEEPD_ADMIN_DATABASE_URL has a password parameter. Put the" >&2
        echo "    password in the URL's user information, or in PGPASSWORD." >&2
        exit 1
    fi
}

# libpq percent-decodes the keys of a URI query, so each key is decoded before
# it is compared. A key=value string is not decoded.
pg_has_password_param() {
    local pattern='(^|[[:space:]])password[[:space:]]*=' params param key
    if [[ ! "$ADMIN_URL" =~ ^[a-zA-Z]+:// ]]; then
        [[ "$ADMIN_URL" =~ $pattern ]]
        return
    fi
    [[ "$ADMIN_URL" == *\?* ]] || return 1
    IFS='&' read -ra params <<< "${ADMIN_URL#*\?}"
    for param in ${params[@]+"${params[@]}"}; do
        key=${param%%=*}
        key=${key//\\/\\\\}
        [ "$(printf '%b' "${key//%/\\x}")" = password ] && return 0
    done
    return 1
}

# Upkeepd refuses to start unless instance.key holds the base64 of 32 bytes
# (internal/config/secret.go), so a backup or restore of any other file gives
# an instance that cannot run.
# Upkeepd trims the ends of the file and its decoder skips line breaks, so
# those are allowed and any other space is not.
valid_instance_key() {
    local pattern='^[[:space:]]*[A-Za-z0-9+/]{43}=[[:space:]]*$'
    [ -f "$1" ] && [ ! -L "$1" ] && [ $(($(wc -c < "$1"))) -le 128 ] &&
        [[ "$(tr -d '\r\n' < "$1")" =~ $pattern ]]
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
