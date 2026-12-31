#!/usr/bin/env bash
# Create a local backup archive of Relay Manager configuration and persistent data.
# The archive contains secrets (hbbs private key, admin password hash, hook token):
# it is created with 0600 permissions and must never be uploaded anywhere.
#
# Usage: scripts/backup.sh [--output <dir>] [--label <name>]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

OUT_DIR="$RRM_ROOT/backups"
LABEL=""
while [ $# -gt 0 ]; do
  case "$1" in
    --output) OUT_DIR="${2:-}"; shift 2 ;;
    --label) LABEL="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,7p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

mkdir -p "$OUT_DIR"
TS="$(date -u +%Y%m%d-%H%M%S)"
SUFFIX=""
[ -n "$LABEL" ] && SUFFIX="-$LABEL"
FILE="$OUT_DIR/rrm-backup-$TS$SUFFIX.tar.gz"

cd "$RRM_ROOT"
ITEMS=()
for p in config data .env build/versions.json; do
  [ -e "$p" ] && ITEMS+=("$p")
done
[ "${#ITEMS[@]}" -gt 0 ] || die "nothing to back up (expected config/, data/, .env or build/versions.json under $RRM_ROOT)"

umask 077
tar -czf "$FILE" --exclude 'data/manager/logs/*.log.[0-9]*' "${ITEMS[@]}"
chmod 600 "$FILE"
SHA="$(python3 - "$FILE" <<'PY'
import hashlib, sys
h = hashlib.sha256()
with open(sys.argv[1], "rb") as f:
    for chunk in iter(lambda: f.read(1 << 20), b""):
        h.update(chunk)
print(h.hexdigest())
PY
)"
printf '%s  %s\n' "$SHA" "$(basename "$FILE")" > "$FILE.sha256"
SIZE="$(wc -c < "$FILE" | tr -d ' ')"
log "backup created: $FILE ($SIZE bytes)"
log "sha256: $SHA"
log "contains configuration and data (including keys) - keep it private"
echo "$FILE"
