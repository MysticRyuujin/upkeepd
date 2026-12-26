#!/usr/bin/env bash
# Runs backup.sh on a schedule, encrypts the archive, keeps a rotation, and
# copies it off the host. This is the entry point of the upkeepd-backup image.
# See "Scheduled backups" in docs/OPERATIONS.md.
set -euo pipefail
umask 077

SELF=$(realpath "${BASH_SOURCE[0]}")
SCRIPTS=$(dirname "$SELF")
OUT_DIR=${UPKEEPD_BACKUP_DIR:-/backups}
HOUR=${UPKEEPD_BACKUP_HOUR:-3}
KEEP_DAILY=${UPKEEPD_BACKUP_KEEP_DAILY:-14}
KEEP_MONTHLY=${UPKEEPD_BACKUP_KEEP_MONTHLY:-6}
RECIPIENTS=${UPKEEPD_BACKUP_AGE_RECIPIENTS:-}
REMOTE=${UPKEEPD_BACKUP_REMOTE:-}

ENCRYPTED='^upkeepd-[0-9]{8}T[0-9]{6}Z\.tar\.(zst|gz)\.age$'
ARCHIVE='^upkeepd-[0-9]{8}T[0-9]{6}Z\.tar\.(zst|gz)(\.age)?$'
MAX_AGE_HOURS=26

log() { echo "$(date -Iseconds) $*"; }
die() {
    echo "backup-service.sh: $*" >&2
    exit 1
}

check_settings() {
    [[ "$HOUR" =~ ^([01]?[0-9]|2[0-3])$ ]] || die "UPKEEPD_BACKUP_HOUR must be 0 to 23."
    [[ "$KEEP_DAILY" =~ ^[1-9][0-9]*$ ]] || die "UPKEEPD_BACKUP_KEEP_DAILY must be 1 or more."
    [[ "$KEEP_MONTHLY" =~ ^[0-9]+$ ]] || die "UPKEEPD_BACKUP_KEEP_MONTHLY must be 0 or more."
    if [ -n "$REMOTE" ] && [ -z "$RECIPIENTS" ]; then
        die "UPKEEPD_BACKUP_REMOTE needs UPKEEPD_BACKUP_AGE_RECIPIENTS. An archive holds the
    key to every stored credential, so it does not leave the host unencrypted."
    fi
    [ -d "$OUT_DIR" ] || die "$OUT_DIR does not exist. Mount the backup directory there."
}

local_archives() {
    local path name
    for path in "$OUT_DIR"/upkeepd-*; do
        name=${path##*/}
        if [[ -f "$path" && "$name" =~ $1 ]]; then echo "$name"; fi
    done
}

# Reads archive names and prints the ones the rotation keeps: the newest
# KEEP_DAILY, and the first of each of the newest KEEP_MONTHLY months.
kept() {
    LC_ALL=C sort -ru | awk -v daily="$KEEP_DAILY" -v monthly="$KEEP_MONTHLY" '
        NF { name[++n] = $0; month[n] = substr($0, 9, 6); first[month[n]] = n }
        END {
            for (i = 1; i <= n; i++) {
                monthly_copy = first[month[i]] == i && ++months <= monthly
                if (i <= daily || monthly_copy) print name[i]
            }
        }'
}

create_archive() {
    local work archive name base
    rm -f "$OUT_DIR"/.partial-*
    work=$(mktemp -d)
    WORK_DIRS+=("$work")
    # Archive names have one-second precision. Hold the backup lock until
    # a second run can use a new name without replacing the first copy.
    base="$OUT_DIR/upkeepd-$(date -u +%Y%m%dT%H%M%SZ).tar.zst"
    if [[ -e "$base" || -e "$base.age" ]]; then sleep 1; fi
    # The service cannot stop the app, so it accepts what --live costs.
    "$SCRIPTS/backup.sh" --live "$work" >/dev/null
    archive=$(find "$work" -maxdepth 1 -name 'upkeepd-*.tar.zst')
    name=${archive##*/}
    if [ -n "$RECIPIENTS" ]; then
        tr -s ', \t' '\n' <<< "$RECIPIENTS" > "$work/recipients"
        name="$name.age"
        age --encrypt --recipients-file "$work/recipients" \
            --output "$OUT_DIR/.partial-$name" "$archive"
    else
        cp "$archive" "$OUT_DIR/.partial-$name"
    fi
    mv --update=none-fail "$OUT_DIR/.partial-$name" "$OUT_DIR/$name"
    rm -rf "$work"
    touch "$OUT_DIR/.last-archive"
    log "wrote $name"
}

prune_local() {
    local all keep name
    all=$(local_archives "$ARCHIVE")
    keep=$(kept <<< "$all")
    while IFS= read -r name; do
        if [ -n "$name" ] && ! grep -qxF "$name" <<< "$keep"; then
            rm -- "$OUT_DIR/$name"
        fi
    done <<< "$all"
}

# The rotation runs over both sides together, so an archive that only the
# remote still has can never make this upload one that it then deletes.
sync_remote() {
    local listing remote mine keep work name
    rclone mkdir "$REMOTE"
    listing=$(rclone lsf --files-only --max-depth 1 "$REMOTE")
    remote=$(grep -E "$ENCRYPTED" <<< "$listing" || true)
    mine=$(local_archives "$ENCRYPTED")
    keep=$(printf '%s\n%s\n' "$mine" "$remote" | kept)
    work=$(mktemp -d)
    WORK_DIRS+=("$work")
    grep -xF "$keep" <<< "$mine" > "$work/upload" || die "no local archive to upload"
    rclone copy --immutable --files-from "$work/upload" "$OUT_DIR" "$REMOTE"
    # Nothing is deleted until every local archive is proved to be there.
    rclone check --one-way --files-from "$work/upload" "$OUT_DIR" "$REMOTE" 2> "$work/check" || {
        cat "$work/check" >&2
        die "the remote copies do not match"
    }
    while IFS= read -r name; do
        if [ -n "$name" ] && ! grep -qxF "$name" <<< "$keep"; then
            rclone deletefile "${REMOTE%/}/$name"
        fi
    done <<< "$remote"
    log "remote has $(wc -l < "$work/upload") local archive(s)"
}

# The archive is due when none was made since the last scheduled time.
due() {
    local now scheduled
    [ -e "$OUT_DIR/.last-archive" ] || return 0
    now=$(date +%s)
    scheduled=$(date -d "$(date +%F) $HOUR:00" +%s)
    if [ "$scheduled" -gt "$now" ]; then scheduled=$((scheduled - 86400)); fi
    [ "$(stat -c %Y "$OUT_DIR/.last-archive")" -lt "$scheduled" ]
}

WORK_DIRS=()
finish() {
    local status=$?
    rm -rf ${WORK_DIRS[@]+"${WORK_DIRS[@]}"}
    if [ "$status" -ne 0 ]; then date -Iseconds > "$OUT_DIR/.failed"; fi
}

# $1 is "now" to make an archive at once, or "if-due" to follow the schedule.
backup() {
    check_settings
    exec 9> "$OUT_DIR/.lock"
    flock -n 9 || die "another backup is running"
    trap finish EXIT
    if [ "$1" = now ] || due; then
        create_archive
        prune_local
    elif [ ! -e "$OUT_DIR/.failed" ] && [ -e "$OUT_DIR/.last-success" ]; then
        return 0
    fi
    if [ -n "$REMOTE" ]; then sync_remote; fi
    rm -f "$OUT_DIR/.failed"
    touch "$OUT_DIR/.last-success"
    log "backup ok"
}

# Each run is its own process, because bash ignores "set -e" inside a function
# that is tested by an if.
serve() {
    local pid=""
    check_settings
    trap 'if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; fi; exit 0' TERM INT
    log "daily backup at $HOUR:00 $(date +%Z), ${REMOTE:-no remote}"
    while :; do
        local pause=300
        "$SELF" if-due &
        pid=$!
        if ! wait "$pid"; then
            log "backup FAILED, retrying in 1h" >&2
            pause=3600
        fi
        sleep "$pause" &
        pid=$!
        wait "$pid" || true
    done
}

healthy() {
    local age
    if [ -e "$OUT_DIR/.failed" ]; then
        echo "the backup at $(cat "$OUT_DIR/.failed") failed"
        return 1
    fi
    [ -e "$OUT_DIR/.last-success" ] || { echo "no backup yet"; return 1; }
    age=$((($(date +%s) - $(stat -c %Y "$OUT_DIR/.last-success")) / 3600))
    echo "last backup ${age}h ago"
    [ "$age" -lt "$MAX_AGE_HOURS" ]
}

restore() {
    local archive=${1:?usage: restore <archive>} identity work plain
    if [[ "$archive" == *.age ]]; then
        identity=${UPKEEPD_BACKUP_AGE_IDENTITY:-/identity}
        [ -r "$identity" ] || die "mount the age identity at $identity to open $archive"
        work=$(mktemp -d)
        # shellcheck disable=SC2064  # The path is fixed here.
        trap "rm -rf '$work'" EXIT
        plain="$work/$(basename "$archive" .age)"
        age --decrypt --identity "$identity" --output "$plain" "$archive"
        archive=$plain
    fi
    "$SCRIPTS/restore.sh" "$archive"
}

case "${1:-serve}" in
    serve) serve ;;
    now | if-due) backup "$1" ;;
    healthy) healthy ;;
    restore) restore "${2:-}" ;;
    *) die "usage: serve | now | healthy | restore <archive>" ;;
esac
