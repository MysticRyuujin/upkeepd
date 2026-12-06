#!/usr/bin/env bash
# Backs up an Upkeepd instance: the database, the instance secret, and the
# uploaded files (attachments and profile pictures).
#
# All three are required. A database restored without its instance secret still
# has every Google refresh token and iCloud app password on disk, but encrypted
# under a key that no longer exists, so every calendar integration has to be
# reconnected by hand. Attachment metadata lives in the database while the
# bytes live on the data volume, so a database-only backup restores rows whose
# files are gone.
#
# Run this as a DATABASE ADMIN, not as the role Upkeepd serves with. The app
# role is deliberately subject to FORCE ROW LEVEL SECURITY, and pg_dump refuses
# to run under it rather than write a silently partial backup. Set
# UPKEEPD_ADMIN_DATABASE_URL to a superuser or BYPASSRLS connection.
set -euo pipefail

# The archive holds the instance secret and every household's data, and so do
# the intermediate files. Nothing here may be readable by another user even for
# the moment before a chmod.
umask 077

# --live accepts an archive that may be internally inconsistent, for the case
# where taking the instance down is worse than the risk. Without it, a backup
# taken while somebody is uploading can capture a row whose file it missed, and
# that only shows up as a broken link at restore time, long after anyone could
# connect the two.
LIVE=0
ARGS=()
for arg in "$@"; do
    case "$arg" in
        --live) LIVE=1 ;;
        *) ARGS+=("$arg") ;;
    esac
done

OUT_DIR=${ARGS[0]:-./backups}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
DEST="$OUT_DIR/upkeepd-$STAMP"

ADMIN_URL=${UPKEEPD_ADMIN_DATABASE_URL:-}
if [ -z "$ADMIN_URL" ]; then
    cat >&2 <<'MSG'
backup.sh: UPKEEPD_ADMIN_DATABASE_URL is required.

Upkeepd's own DATABASE_URL points at a role that row-level security applies
to, and pg_dump cannot read through that. Use an admin connection, for
example the postgres superuser:

  UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres:PASSWORD@host:5432/upkeepd

With the bundled compose stack that password is POSTGRES_ADMIN_PASSWORD.
MSG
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

# Refuse a live instance unless --live accepts what that costs. The app role is
# the one Upkeepd serves with, so a connection under it is a writer that can
# land between the two halves of this backup.
APP_ROLE=${UPKEEPD_DB_USER:-upkeepd}
if [ "$LIVE" -eq 0 ]; then
    writers=$(psql "$ADMIN_URL" -tAX -c \
        "SELECT count(*) FROM pg_stat_activity
         WHERE usename = '$APP_ROLE' AND pid <> pg_backend_pid()" 2>/dev/null || echo "")
    if [ -z "$writers" ]; then
        echo "backup.sh: could not check for live writers. Use --live to skip the check." >&2
        exit 1
    fi
    if [ "$writers" -gt 0 ]; then
        cat >&2 <<MSG
backup.sh: $writers connection(s) are open as "$APP_ROLE".

An upload writes its file and then its row, and a delete removes its row and
then its file, so a backup taken across a live instance can archive a row whose
file it missed. That restores as a broken attachment link, and nothing notices
until somebody opens it.

Stop the app and run this again, or pass --live to accept an archive that may
be inconsistent:

  $0 --live ${ARGS[0]:-./backups}
MSG
        exit 1
    fi
fi

mkdir -p "$DEST"

for dir in attachments avatars; do
    [ -d "$DATA_DIR/$dir" ] || continue
    echo "copying $dir..."
    # Preserved as directories rather than nested tars so a single missing
    # photo can be recovered without unpacking the whole archive twice.
    cp -a "$DATA_DIR/$dir" "$DEST/$dir"
    echo "  $(find "$DEST/$dir" -type f | wc -l) file(s)"
done

# The dump comes after the files. Neither order is safe while the app is live,
# and this one is not the exception it used to claim to be.
#
# An upload writes the file first and the row second. So an upload that starts
# and commits between these two steps has its file missed by the copy and its
# row captured by the dump: a row pointing at a file that was never archived.
# Dumping first would swap which end breaks rather than fixing it, because a
# delete removes the row first and sweeps the file afterwards: a file swept
# between the dump and the copy leaves a dumped row with no file again.
#
# There is no ordering that closes both. Stop the writers, which is what the
# check above insists on unless --live says otherwise.
echo "dumping database..."
# Custom format so pg_restore can run in parallel and select objects.
pg_dump --format=custom --no-owner --no-privileges \
    --file "$DEST/upkeepd.dump" "$ADMIN_URL"

if [ -f "$DATA_DIR/instance.key" ]; then
    echo "copying instance secret..."
    cp "$DATA_DIR/instance.key" "$DEST/instance.key"
    chmod 600 "$DEST/instance.key"
else
    echo "WARNING: no instance.key at $DATA_DIR. Provider credentials will" >&2
    echo "         not be recoverable from this backup." >&2
fi


tar -czf "$DEST.tar.gz" -C "$OUT_DIR" "upkeepd-$STAMP"
rm -rf "$DEST"
chmod 600 "$DEST.tar.gz"

echo "wrote $DEST.tar.gz"
echo
echo "This archive contains the key that decrypts every stored provider"
echo "credential. Store it as you would a password database."
