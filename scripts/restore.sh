#!/usr/bin/env bash
# Restore configuration and data from a backup archive created by scripts/backup.sh.
# A safety backup of the current state is taken first; containers are stopped during restore.
#
# Usage: scripts/restore.sh <backup.tar.gz> [--yes]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

ARCHIVE=""
ASSUME_YES=0
while [ $# -gt 0 ]; do
  case "$1" in
    --yes|-y) ASSUME_YES=1; shift ;;
    -h|--help) sed -n '2,6p' "$0"; exit 0 ;;
    -*) die "unknown option: $1" ;;
    *) ARCHIVE="$1"; shift ;;
  esac
done
[ -n "$ARCHIVE" ] || die "usage: $0 <backup.tar.gz> [--yes]"
[ -f "$ARCHIVE" ] || die "backup archive not found: $ARCHIVE"
ARCHIVE="$(cd "$(dirname "$ARCHIVE")" && pwd)/$(basename "$ARCHIVE")"

# Verify the archive's checksum when a .sha256 file sits next to it.
if [ -f "$ARCHIVE.sha256" ]; then
  log "verifying sha256 checksum"
  EXPECTED="$(awk '{print $1}' "$ARCHIVE.sha256")"
  ACTUAL="$(python3 - "$ARCHIVE" <<'PY'
import hashlib, sys
h = hashlib.sha256()
with open(sys.argv[1], "rb") as f:
    for chunk in iter(lambda: f.read(1 << 20), b""):
        h.update(chunk)
print(h.hexdigest())
PY
)"
  [ "$EXPECTED" = "$ACTUAL" ] || die "checksum mismatch for $ARCHIVE (expected $EXPECTED, got $ACTUAL)"
fi

# Validate archive members before extracting: only config/, data/, .env, build/versions.json allowed.
BAD="$(python3 - "$ARCHIVE" <<'PY'
import sys, tarfile
allowed = ("config/", "data/", ".env", "build/versions.json")
bad = []
with tarfile.open(sys.argv[1], "r:gz") as tf:
    for m in tf.getmembers():
        name = m.name.lstrip("./")
        if name in ("", "."):
            continue
        if name.startswith("/") or ".." in name.split("/") or not (name.startswith(allowed) or name == ".env"):
            bad.append(m.name)
print("\n".join(bad))
PY
)" || die "cannot read backup archive: $ARCHIVE"
[ -z "$BAD" ] || die "archive contains unexpected entries, refusing to restore: $BAD"

if [ "$ASSUME_YES" != "1" ]; then
  printf 'Restore %s into %s ? Current config/data will be replaced (a safety backup is taken first). [y/N] ' "$ARCHIVE" "$RRM_ROOT"
  read -r ans
  case "$ans" in y|Y|yes|YES) ;; *) die "aborted by user" ;; esac
fi

# Safe extraction to a staging directory inside backups/.
STAGE="$RRM_ROOT/backups/.restore-stage-$$"
SAFETY="$RRM_ROOT/backups/restore-pre-$(date -u +%Y%m%d-%H%M%S)"
mkdir -p "$STAGE" "$SAFETY"
trap 'rm -rf "$STAGE"' EXIT
tar -xzf "$ARCHIVE" -C "$STAGE"

# Safety backup of the current state (best effort).
if [ -d "$RRM_ROOT/config" ] || [ -d "$RRM_ROOT/data" ]; then
  log "creating safety backup of current state in $SAFETY"
  for p in config data .env build/versions.json; do
    if [ -e "$RRM_ROOT/$p" ]; then
      mkdir -p "$SAFETY/$(dirname "$p")"
      cp -a "$RRM_ROOT/$p" "$SAFETY/$p"
    fi
  done
fi

# Stop running RRM containers (only the rrm compose project).
if command -v docker >/dev/null 2>&1 && [ -f "$RRM_ROOT/.env" ] && docker inspect rrm-manager >/dev/null 2>&1; then
  log "stopping RRM containers"
  docker compose -f "$RRM_ROOT/deploy/docker-compose.yml" --env-file "$RRM_ROOT/.env" -p rrm stop || warn "compose stop failed (continuing)"
fi

log "restoring files"
for p in config data build/versions.json; do
  if [ -e "$STAGE/$p" ]; then
    rm -rf "${RRM_ROOT:?}/$p"
    mkdir -p "$(dirname "$RRM_ROOT/$p")"
    cp -a "$STAGE/$p" "$RRM_ROOT/$p"
  fi
done
if [ -e "$STAGE/.env" ]; then
  cp -a "$STAGE/.env" "$RRM_ROOT/.env"
  chmod 600 "$RRM_ROOT/.env"
fi

if command -v docker >/dev/null 2>&1 && [ -f "$RRM_ROOT/.env" ] && [ -f "$RRM_ROOT/deploy/docker-compose.yml" ]; then
  log "starting RRM containers"
  docker compose -f "$RRM_ROOT/deploy/docker-compose.yml" --env-file "$RRM_ROOT/.env" -p rrm up -d || warn "compose up failed; start manually with ./manage.sh start"
  sleep 2
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --max-time 3 http://127.0.0.1:"$(grep -E '^RRM_API_PORT=' "$RRM_ROOT/.env" | cut -d= -f2 | tr -d '"' || echo 18080)"/healthz >/dev/null 2>&1 \
      && log "manager healthz OK" || warn "manager healthz not reachable yet; check ./manage.sh logs"
  fi
fi
log "restore complete (safety copy: $SAFETY)"
