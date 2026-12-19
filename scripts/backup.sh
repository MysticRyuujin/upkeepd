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

# shellcheck source=scripts/lib/pg.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/pg.sh"
pg_split_password backup.sh

DATA_DIR=${UPKEEPD_DATA_DIR:-/data}

# A wrong data directory would otherwise give a database-only archive that
# looks like a good backup. Upkeepd creates all three at first start.
if ! valid_instance_key "$DATA_DIR/instance.key" || [ ! -d "$DATA_DIR/attachments" ] ||
    [ ! -d "$DATA_DIR/avatars" ]; then
    echo "backup.sh: $DATA_DIR must hold a valid instance.key, attachments/ and avatars/." >&2
    echo "           Set UPKEEPD_DATA_DIR to Upkeepd's data directory." >&2
    exit 1
fi

# Refuse a live instance unless --live accepts what that costs. The app role is
# the one Upkeepd serves with, so a connection under it is a writer that can
# land between the two halves of this backup.
APP_ROLE=${UPKEEPD_DB_USER:-upkeepd}
if [ "$LIVE" -eq 0 ] &&
    ! pg_require_no_app_connections backup.sh " Use --live to skip the check."; then
    cat >&2 <<MSG
backup.sh: $APP_CONNECTIONS connection(s) are open as "$APP_ROLE".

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

# The archive is built under a private name and published only once it reads
# back, so a scheduler never sees a partial file under a final name.
mkdir -p "$OUT_DIR"
STAGING=$(mktemp -d "$OUT_DIR/.upkeepd-XXXXXX")
trap 'rm -rf "$STAGING"' EXIT
DEST="$STAGING/upkeepd-$STAMP"
FINAL="$OUT_DIR/upkeepd-$STAMP.tar.zst"
mkdir "$DEST"

for dir in attachments avatars; do
    echo "copying $dir..."
    # Preserved as directories rather than nested tars so a single missing
    # photo can be recovered without unpacking the whole archive twice.
    cp -a "$DATA_DIR/$dir" "$DEST/$dir"
    echo "  $(find "$DEST/$dir" -type f | wc -l) file(s)"
done

# The dump comes after the files. Neither order is safe while the app is live.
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
# Not compressed here, because zstd does better on the whole archive.
pg_dump --format=custom --compress=none --no-owner --no-privileges \
    --file "$DEST/upkeepd.dump" --dbname "$ADMIN_URL"

echo "copying instance secret..."
cp "$DATA_DIR/instance.key" "$DEST/instance.key"
chmod 600 "$DEST/instance.key"

tar -cf - -C "$STAGING" "upkeepd-$STAMP" | zstd -q -10 -T0 -o "$DEST.tar.zst"
zstd -dqc "$DEST.tar.zst" | tar -tf - >/dev/null
chmod 600 "$DEST.tar.zst"
# ln refuses an existing name, where mv would replace another run's archive.
if ! ln "$DEST.tar.zst" "$FINAL"; then
    echo "backup.sh: could not publish $FINAL. Another backup may have taken the name." >&2
    exit 1
fi

echo "wrote $FINAL"
echo
echo "This archive contains the key that decrypts every stored provider"
echo "credential. Store it as you would a password database."
