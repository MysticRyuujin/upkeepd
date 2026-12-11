#!/usr/bin/env bash
# Prints the CHANGELOG.md section for a tag, and fails if there is none.
set -euo pipefail

tag="${1:?usage: release-notes.sh vX.Y.Z}"
changelog="${2:-CHANGELOG.md}"

notes="$(awk -v head="## ${tag}" '
  $0 == head { found = 1; next }
  found && /^## / { exit }
  found { print }
' "$changelog")"

# Trim blank lines at both ends; an empty section counts as missing.
notes="$(printf '%s\n' "$notes" | sed -e '/./,$!d' | sed -e ':a' -e '/^\n*$/{$d;N;ba' -e '}')"
if [[ -z "${notes//[[:space:]]/}" ]]; then
  echo "error: ${changelog} has no notes under \"## ${tag}\"" >&2
  exit 1
fi
printf '%s\n' "$notes"
