#!/usr/bin/env bash
# Restores an Upkeepd backup produced by scripts/backup.sh.
#
# Run this as a DATABASE ADMIN, for the same reason as backup.sh: restoring
# writes rows that row-level security would otherwise block.
#
# After restoring, Upkeepd is older than the calendars it syncs with. Google or
# a CalDAV server may hold events this database has never seen. Upkeepd
# reconciles on the next sync using the marker it writes into every event it
# owns, so run Sync for each calendar account before trusting the calendar state.
set -euo pipefail

# The staging and .pre-restore directories hold the instance secret and full
# database dumps.
umask 077

ARCHIVE=${1:?usage: restore.sh <backup.tar.zst>}

ADMIN_URL=${UPKEEPD_ADMIN_DATABASE_URL:-}
if [ -z "$ADMIN_URL" ]; then
    echo "restore.sh: set UPKEEPD_ADMIN_DATABASE_URL to an admin connection." >&2
    echo "            Upkeepd's own DATABASE_URL cannot write through row-level security." >&2
    exit 1
fi

# shellcheck source=scripts/lib/pg.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/pg.sh"
pg_split_password restore.sh

DATA_DIR=${UPKEEPD_DATA_DIR:-/data}
APP_ROLE=${UPKEEPD_DB_USER:-upkeepd}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
ITEMS=(attachments avatars instance.key)

if ! pg_require_no_app_connections restore.sh ""; then
    echo "restore.sh: $APP_CONNECTIONS connection(s) are open as \"$APP_ROLE\". Stop Upkeepd first." >&2
    exit 1
fi

# Until the database restore starts, a failure has changed nothing, so this
# run's staging and .pre-restore directories go too. After that they are what
# RECOVERY.txt points at, so they stay.
WORK=$(mktemp -d)
STAGE=""
SAVED=""
LIVE_CHANGE=0
cleanup() {
    rm -rf "$WORK"
    if [ "$LIVE_CHANGE" -eq 0 ]; then
        rm -rf ${STAGE:+"$STAGE"} ${SAVED:+"$SAVED"}
    fi
}
trap cleanup EXIT

# Archives from before v0.1.6 are gzip.
case "$ARCHIVE" in
    *.gz) tar -xzf "$ARCHIVE" -C "$WORK" ;;
    *) zstd -dqc "$ARCHIVE" | tar -xf - -C "$WORK" ;;
esac
SRC=$(find "$WORK" -maxdepth 1 -type d -name 'upkeepd-*' | head -1)
if [ -z "$SRC" ] || [ ! -f "$SRC/upkeepd.dump" ]; then
    echo "restore.sh: archive does not look like an Upkeepd backup" >&2
    exit 1
fi

# The database holds credentials encrypted with the key of the instance it came
# from. Any other key, such as the one a fresh instance generated, cannot read
# them, so an archive without a key needs the matching one named.
KEY_SOURCE="$SRC/instance.key"
if [ ! -e "$KEY_SOURCE" ] && [ ! -L "$KEY_SOURCE" ]; then
    if [ -z "${UPKEEPD_INSTANCE_KEY:-}" ]; then
        echo "restore.sh: the archive has no instance.key. Set UPKEEPD_INSTANCE_KEY to the" >&2
        echo "            instance.key of the instance this backup came from." >&2
        exit 1
    fi
    KEY_SOURCE=$UPKEEPD_INSTANCE_KEY
fi
if ! valid_instance_key "$KEY_SOURCE"; then
    echo "restore.sh: $KEY_SOURCE is not a valid instance key. Upkeepd needs a regular" >&2
    echo "            file that holds the base64 of 32 bytes." >&2
    exit 1
fi

# A rollback empties public and loads the saved dump, which is exact only when
# public is the one schema on both sides. Refuse any other layout here, before
# anything changes.
db_schemas=$(psql -tAX --dbname "$ADMIN_URL" -c \
    "SELECT count(*) FROM pg_namespace
     WHERE nspname NOT IN ('public', 'information_schema') AND nspname NOT LIKE 'pg\_%'")
archive_schemas=$(pg_restore --list "$SRC/upkeepd.dump" | grep -cE '^[0-9]+; [0-9]+ [0-9]+ SCHEMA ' || true)
if [ "$db_schemas" != 0 ] || [ "$archive_schemas" != 0 ]; then
    echo "restore.sh: the database has $db_schemas schema(s) besides public, and the" >&2
    echo "            archive has $archive_schemas. This script restores only a database whose" >&2
    echo "            one schema is public. See \"Restore\" in docs/OPERATIONS.md." >&2
    exit 1
fi

# Staged on the data volume, so the swap below is a rename and a full disk
# shows up here, before anything live has changed.
mkdir -p "$DATA_DIR"
STAGE=$(mktemp -d "$DATA_DIR/.restore-$STAMP-XXXXXX")
STAGED=()
for item in "${ITEMS[@]}"; do
    from="$SRC/$item"
    [ "$item" = instance.key ] && from=$KEY_SOURCE
    if [ ! -e "$from" ]; then
        echo "WARNING: backup has no $item. Keeping the current one." >&2
        continue
    fi
    echo "staging $item..."
    cp -a "$from" "$STAGE/$item"
    STAGED+=("$item")
done
chmod -R u=rwX,go= "$STAGE"
if [ "$(id -u)" -eq 0 ]; then
    # Upkeepd runs as a non-root user that could not read files left owned by
    # root. A fresh volume is owned by root itself, so the owner can be given.
    chown -R "${UPKEEPD_DATA_OWNER:-$(stat -c '%u:%g' "$DATA_DIR" 2>/dev/null || stat -f '%u:%g' "$DATA_DIR")}" "$STAGE"
fi

# The dump empties search_path, so every name in these is qualified.
ownership_sql() {
    cat <<SQL
DO \$\$
DECLARE
    obj record;
BEGIN
    EXECUTE format('ALTER SCHEMA public OWNER TO %I', '$APP_ROLE');
    FOR obj IN
        SELECT c.relname FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relkind IN ('r','p','v','m')
    LOOP
        EXECUTE format('ALTER TABLE public.%I OWNER TO %I', obj.relname, '$APP_ROLE');
    END LOOP;
    -- A sequence that a table owns, such as an identity column's, moved with
    -- its table and cannot be changed on its own.
    FOR obj IN
        SELECT c.relname FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relkind = 'S'
          AND NOT EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid
                AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a','i'))
    LOOP
        EXECUTE format('ALTER SEQUENCE public.%I OWNER TO %I', obj.relname, '$APP_ROLE');
    END LOOP;
    FOR obj IN
        SELECT t.typname FROM pg_type t
        JOIN pg_namespace n ON n.oid = t.typnamespace
        WHERE n.nspname = 'public' AND t.typtype = 'e'
    LOOP
        EXECUTE format('ALTER TYPE public.%I OWNER TO %I', obj.typname, '$APP_ROLE');
    END LOOP;
    FOR obj IN
        SELECT p.proname, pg_get_function_identity_arguments(p.oid) AS args
        FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
        WHERE n.nspname = 'public'
    LOOP
        EXECUTE format('ALTER FUNCTION public.%I(%s) OWNER TO %I',
                       obj.proname, obj.args, '$APP_ROLE');
    END LOOP;
END
\$\$;
SQL
}

rls_sql() {
    cat <<SQL
DO \$\$
DECLARE
    obj record;
    t text;
BEGIN
    -- The tenant tables that Upkeepd's startup isolation check requires
    -- (internal/store/db.go). A dump without their policies rolls back here
    -- rather than restoring an instance that refuses to start.
    FOREACH t IN ARRAY ARRAY[
        'task_categories', 'asset_types', 'assets', 'meters', 'meter_readings',
        'tasks', 'schedule_revisions', 'meter_conditions', 'task_dependencies',
        'task_occurrences', 'completions', 'attachments',
        'calendar_accounts', 'external_events', 'sync_cursors',
        'audit_log', 'households', 'household_members', 'completion_tokens',
        'ics_feeds', 'oauth_states', 'occurrence_tombstones', 'watch_channels'
    ] LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', t);
        IF NOT EXISTS (SELECT 1 FROM pg_policies
                       WHERE schemaname = 'public' AND tablename = t) THEN
            RAISE EXCEPTION 'table public.% has no row-level security policy', t;
        END IF;
    END LOOP;
    FOR obj IN
        SELECT c.relname FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relrowsecurity AND NOT c.relforcerowsecurity
    LOOP
        EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', obj.relname);
    END LOOP;
END
\$\$;
SQL
}

echo "saving the current database..."
SAVED=$(mktemp -d "$DATA_DIR/.pre-restore-$STAMP-XXXXXX")
pg_dump --format=custom --file "$SAVED/upkeepd.dump" --dbname "$ADMIN_URL"
# Rolled back into an emptied schema, because pg_restore --clean drops only
# what the saved dump holds and would leave the restored tables behind.
{
    printf 'SET client_min_messages = warning;\nDROP SCHEMA public CASCADE;\nCREATE SCHEMA public;\n'
    pg_restore --no-owner --file - "$SAVED/upkeepd.dump"
    ownership_sql
} > "$SAVED/rollback.sql"

# An item that did not exist before the restore is marked with ITEM.absent, so
# a rollback removes it instead of keeping the one from the backup.
cat > "$SAVED/rollback.sh" <<SH
#!/bin/sh
# Puts back the database and files from before the restore of $ARCHIVE.
# Stop Upkeepd first, and set PGPASSWORD to the admin password.
set -eu
psql -v ON_ERROR_STOP=1 --single-transaction --quiet \\
    --dbname '$ADMIN_URL' --file '$SAVED/rollback.sql' >/dev/null
for item in ${ITEMS[*]}; do
    if [ -e '$SAVED'/"\$item" ]; then
        rm -rf '$DATA_DIR'/"\$item"
        mv '$SAVED'/"\$item" '$DATA_DIR'/"\$item"
    elif [ -e '$SAVED'/"\$item.absent" ]; then
        rm -rf '$DATA_DIR'/"\$item"
    fi
done
echo "rolled back to the state from before the restore"
SH

cat > "$SAVED/finish.sh" <<SH
#!/bin/sh
# Moves the files from $ARCHIVE into place, for a restore that stopped after
# the database was restored. Stop Upkeepd first.
set -eu
for item in ${ITEMS[*]}; do
    if [ -e '$STAGE'/"\$item" ]; then
        if [ -e '$DATA_DIR'/"\$item" ]; then
            mv '$DATA_DIR'/"\$item" '$SAVED'/"\$item"
        else
            : > '$SAVED'/"\$item.absent"
        fi
        mv '$STAGE'/"\$item" '$DATA_DIR'/"\$item"
    fi
done
echo "moved the restored files into place"
SH
chmod 700 "$SAVED/rollback.sh" "$SAVED/finish.sh"

cat > "$SAVED/RECOVERY.txt" <<TXT
A restore of $ARCHIVE started at $STAMP.

$SAVED/upkeepd.dump is the database from before the restore.
The files from the backup are staged in $STAGE.
When a staged item replaces the current one, the current one moves here.

Stop Upkeepd before running either script, and set PGPASSWORD to the admin
password.

To roll back to the state before the restore, run $SAVED/rollback.sh.
To finish a restore that stopped after the database was restored, run
$SAVED/finish.sh.
TXT
echo "recovery steps: $SAVED/RECOVERY.txt"

echo "restoring database..."
# --clean drops existing objects first, so a restore over a live schema does
# not leave a half-migrated mixture of two versions.
#
# --no-owner because a custom archive carries ownership even though backup.sh
# passes --no-owner, and a dump from a differently named role would not
# restore. Ownership is reasserted for this deployment's role at the end.
#
# The SQL is written to a file first, so psql runs one complete script in one
# transaction and a pg_restore failure cannot commit half of it.
pg_restore --clean --if-exists --no-owner --file "$WORK/restore.sql" "$SRC/upkeepd.dump"

{ ownership_sql; rls_sql; } >> "$WORK/restore.sql"

LIVE_CHANGE=1
status=0
psql -v ON_ERROR_STOP=1 --single-transaction --quiet \
    --dbname "$ADMIN_URL" --file "$WORK/restore.sql" >/dev/null || status=$?
# Status 3 is an error the server reported, so the transaction rolled back. Any
# other failure can be a lost connection after the commit, so the recovery
# files stay.
if [ "$status" -eq 3 ]; then
    rm -rf "$STAGE" "$SAVED"
    echo "restore.sh: the database restore failed and was rolled back." >&2
    echo "            The database, the files and the instance secret are unchanged." >&2
    exit 1
elif [ "$status" -ne 0 ]; then
    echo "restore.sh: psql exited with status $status before it confirmed the restore." >&2
    echo "            The database may or may not be restored. Check it, then follow" >&2
    echo "            $SAVED/RECOVERY.txt." >&2
    exit 1
fi

# Replaced wholesale, not merged: a leftover file from the instance being
# restored over would have no row pointing at it and would never be seen again,
# while still counting against the storage quota.
for item in ${STAGED[@]+"${STAGED[@]}"}; do
    if { if [ -e "$DATA_DIR/$item" ]; then mv "$DATA_DIR/$item" "$SAVED/$item"
         else : > "$SAVED/$item.absent"; fi; } &&
        mv "$STAGE/$item" "$DATA_DIR/$item"; then
        echo "restored $item"
        continue
    fi
    echo "restore.sh: could not move $item into place after the database was restored." >&2
    echo "            Follow $SAVED/RECOVERY.txt:" >&2
    cat "$SAVED/RECOVERY.txt" >&2
    exit 1
done
rmdir "$STAGE"

echo
echo "Restore complete. The state from before it is in $SAVED."
echo "Start Upkeepd and check /readyz, then delete $SAVED."
echo "An isolation failure now means the app role is a superuser or has"
echo "BYPASSRLS. See \"The isolation check\" in docs/OPERATIONS.md."
