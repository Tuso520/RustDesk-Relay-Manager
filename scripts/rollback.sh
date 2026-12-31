#!/usr/bin/env bash
# Roll back to the previous working image recorded in .env after an upgrade.
# The hbbs container is recreated from RRM_HBBS_IMAGE_PREVIOUS; the manager image is
# restored from RRM_MANAGER_IMAGE_PREVIOUS when present.
#
# Usage: scripts/rollback.sh [--yes]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

ASSUME_YES=0
while [ $# -gt 0 ]; do
  case "$1" in
    --yes|-y) ASSUME_YES=1; shift ;;
    -h|--help) sed -n '2,6p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

[ -f "$RRM_ROOT/.env" ] || die ".env not found; nothing to roll back"
CUR_HBBS="$(env_get RRM_HBBS_IMAGE)"
PREV_HBBS="$(env_get RRM_HBBS_IMAGE_PREVIOUS)"
CUR_MGR="$(env_get RRM_MANAGER_IMAGE)"
PREV_MGR="$(env_get RRM_MANAGER_IMAGE_PREVIOUS)"
[ -n "$PREV_HBBS" ] || die "no previous hbbs image recorded in .env (RRM_HBBS_IMAGE_PREVIOUS is empty)"
[ "$PREV_HBBS" != "$CUR_HBBS" ] || die "previous and current hbbs images are identical ($CUR_HBBS)"

if ! command -v docker >/dev/null 2>&1; then
  die "docker not available; cannot roll back containers (manual: set RRM_HBBS_IMAGE=$PREV_HBBS in .env and restart hbbs)"
fi

log "rollback plan: hbbs $CUR_HBBS -> $PREV_HBBS${PREV_MGR:+ ; manager $CUR_MGR -> $PREV_MGR}"
if [ "$ASSUME_YES" != "1" ]; then
  printf 'Proceed with rollback? [y/N] '
  read -r ans
  case "$ans" in y|Y|yes|YES) ;; *) die "aborted by user" ;; esac
fi

log "creating pre-rollback backup"
"$RRM_ROOT/scripts/backup.sh" --label pre-rollback >/dev/null || warn "pre-rollback backup failed (continuing)"

env_set RRM_HBBS_IMAGE "$PREV_HBBS"
env_set RRM_HBBS_IMAGE_PREVIOUS "$CUR_HBBS"
if [ -n "$PREV_MGR" ] && [ "$PREV_MGR" != "$CUR_MGR" ]; then
  env_set RRM_MANAGER_IMAGE "$PREV_MGR"
  env_set RRM_MANAGER_IMAGE_PREVIOUS "$CUR_MGR"
fi

log "recreating containers with previous images"
compose up -d --remove-orphans || die "compose up failed during rollback"

PORT="$(env_get RRM_API_PORT)"; PORT="${PORT:-18080}"
if ! wait_manager_ready "$PORT"; then
  warn "manager did not become ready after rollback; check ./manage.sh logs relay-manager"
  exit 1
fi
if ! wait_hbbs_port 21116; then
  warn "hbbs port 21116 not reachable after rollback; check ./manage.sh logs hbbs"
  exit 1
fi
log "rollback complete: running hbbs image $(env_get RRM_HBBS_IMAGE)"
log "rollback $(date -u +%Y-%m-%dT%H:%M:%SZ): ${CUR_HBBS} -> ${PREV_HBBS}" >> "$RRM_ROOT/backups/rollback-history.log" 2>/dev/null || true
