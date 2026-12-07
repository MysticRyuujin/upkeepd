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

ARCHIVE=${1:?usage: restore.sh <backup.tar.gz>}

ADMIN_URL=${UPKEEPD_ADMIN_DATABASE_URL:-}
if [ -z "$ADMIN_URL" ]; then
    echo "restore.sh: set UPKEEPD_ADMIN_DATABASE_URL to an admin connection." >&2
    echo "            Upkeepd's own DATABASE_URL cannot write through row-level security." >&2
    exit 1
fi

# A command line is readable by every user on the host through ps, so the
# password leaves the URL and reaches libpq through the environment.
if [[ "$ADMIN_URL" =~ ^([a-zA-Z]+://[^:/@]*):([^@]*)@(.*)$ ]]; then
    encoded=${BASH_REMATCH[2]//\\/\\\\}
    PGPASSWORD=$(printf '%b' "${encoded//%/\\x}")
    export PGPASSWORD
    ADMIN_URL="${BASH_REMATCH[1]}@${BASH_REMATCH[3]}"
fi

DATA_DIR=${UPKEEPD_DATA_DIR:-/data}
APP_ROLE=${UPKEEPD_DB_USER:-upkeepd}

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

tar -xzf "$ARCHIVE" -C "$WORK"
SRC=$(find "$WORK" -maxdepth 1 -type d -name 'upkeepd-*' | head -1)
if [ -z "$SRC" ]; then
    echo "restore.sh: archive does not look like an Upkeepd backup" >&2
    exit 1
fi

for dir in attachments avatars; do
    [ -d "$SRC/$dir" ] || continue
    echo "restoring $dir..."
    mkdir -p "$DATA_DIR"
    # Replaced wholesale, not merged: a leftover file from the instance being
    # restored over would have no row pointing at it and would never be seen
    # again, while still counting against the storage quota.
    rm -rf "${DATA_DIR:?}/$dir"
    cp -a "$SRC/$dir" "$DATA_DIR/$dir"
    chmod -R u=rwX,go= "$DATA_DIR/$dir"
    echo "  $(find "$DATA_DIR/$dir" -type f | wc -l) file(s)"
done

echo "restoring database..."
# --clean drops existing objects first, so a restore over a live schema does
# not leave a half-migrated mixture of two versions.
#
# Ownership and grants are deliberately restored rather than stripped. A
# restore run with --no-owner leaves every table owned by the admin role, and
# the application role then cannot read its own data: the instance restores
# "successfully" and then fails to start.
pg_restore --clean --if-exists --dbname "$ADMIN_URL" "$SRC/upkeepd.dump"

echo "reasserting ownership for $APP_ROLE..."
# Belt and braces for dumps taken from an instance whose role had a different
# name, where the ownership in the dump does not match this deployment.
psql -v ON_ERROR_STOP=1 --dbname "$ADMIN_URL" <<SQL
DO \$\$
DECLARE
    obj record;
BEGIN
    EXECUTE format('ALTER SCHEMA public OWNER TO %I', '$APP_ROLE');
    FOR obj IN
        SELECT c.relname, c.relkind
        FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relkind IN ('r','S','v','m','p')
    LOOP
        EXECUTE format('ALTER TABLE %I OWNER TO %I', obj.relname, '$APP_ROLE');
    END LOOP;
    FOR obj IN
        SELECT t.typname FROM pg_type t
        JOIN pg_namespace n ON n.oid = t.typnamespace
        WHERE n.nspname = 'public' AND t.typtype = 'e'
    LOOP
        EXECUTE format('ALTER TYPE %I OWNER TO %I', obj.typname, '$APP_ROLE');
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

if [ -f "$SRC/instance.key" ]; then
    mkdir -p "$DATA_DIR"
    cp "$SRC/instance.key" "$DATA_DIR/instance.key"
    chmod 600 "$DATA_DIR/instance.key"
    echo "restored instance secret"
else
    echo "WARNING: backup had no instance.key. Stored provider credentials" >&2
    echo "         cannot be decrypted and must be reconnected." >&2
fi

echo
echo "Restore complete. Start Upkeepd and check /readyz before use."
echo "If readyz reports an isolation failure, re-run 'upkeepd migrate'."
