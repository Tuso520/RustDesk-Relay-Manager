#!/usr/bin/env bash
# Automated upstream upgrade:
#   check target -> backup -> fetch/inject/audit/test/compile candidate -> full test suite
#   -> build candidate Docker image -> admin confirmation -> switch hbbs -> health check
#   -> automatic rollback on failure.
#
# Usage: scripts/upgrade.sh [--version <tag>] [--yes] [--skip-tests] [--no-image]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

TARGET=""
ASSUME_YES=0
SKIP_TESTS=0
NO_IMAGE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --version) TARGET="${2:-}"; shift 2 ;;
    --yes|-y) ASSUME_YES=1; shift ;;
    --skip-tests) SKIP_TESTS=1; shift ;;
    --no-image) NO_IMAGE=1; shift ;;
    -h|--help) sed -n '2,9p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

if [ -z "$TARGET" ]; then
  log "checking latest official stable release"
  TARGET="$(python3 "$RRM_ROOT/scripts/check-update.py" --latest-version)" || die "cannot determine latest upstream release; pass --version <tag>"
fi
HOOK_VERSION="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["hook_version"])' "$RRM_ROOT/overlay/compatibility.json")"
NEW_IMAGE="rrm-hbbs:${TARGET}-hook${HOOK_VERSION}"
log "upgrade target: rustdesk-server $TARGET (hook $HOOK_VERSION, candidate image $NEW_IMAGE)"

if [ -f "$RRM_ROOT/upstream/CURRENT" ] && [ "$(cat "$RRM_ROOT/upstream/CURRENT")" = "$TARGET" ] && ! grep -q "candidate" "$RRM_ROOT/build/versions.json" 2>/dev/null; then
  log "upstream $TARGET is already the current adapted version; rebuilding anyway"
fi

if [ "$ASSUME_YES" != "1" ]; then
  cat <<EOF
Upgrade plan:
  1. backup configuration and data (backups/)
  2. fetch official $TARGET, inject overlay, static audit, hook tests, compile hbbs
  3. run the automated test suite (compatibility harness + blackbox tests)
  4. build Docker image $NEW_IMAGE
  5. notify upgrade confirmation
Production is NOT touched until step 5 succeeds.
EOF
  printf 'Start candidate build now? [y/N] '
  read -r ans
  case "$ans" in y|Y|yes|YES) ;; *) die "aborted by user" ;; esac
fi

# 1. Backup before anything else.
log "step 1/5: backup"
"$RRM_ROOT/scripts/backup.sh" --label pre-upgrade >/dev/null || warn "pre-upgrade backup failed (no data yet?)"

# 2. Candidate build (fetch + inject + audit + hook tests + compile).
log "step 2/5: building candidate $TARGET"
"$RRM_ROOT/scripts/build.sh" --version "$TARGET" || die "candidate build failed; production untouched"

# 3. Full tests. The compatibility harness must pass against the freshly built candidate.
if [ "$SKIP_TESTS" = "0" ]; then
  log "step 3/5: running test suite against candidate"
  if ! "$RRM_ROOT/scripts/test.sh" --no-build --perf; then
    die "candidate test suite failed; upgrade aborted, production untouched"
  fi
else
  warn "step 3/5: tests skipped by --skip-tests (not allowed for production releases)"
fi

# 4. Docker image.
if [ "$NO_IMAGE" = "1" ]; then
  log "step 4/5: image build skipped (--no-image); binaries are in build/"
  log "upgrade candidate ready; deploy manually"
  exit 0
fi
command -v docker >/dev/null 2>&1 || die "docker not available; cannot build/deploy image (use --no-image to only build binaries)"

log "step 4/5: building Docker image $NEW_IMAGE"
docker build -f "$RRM_ROOT/deploy/Dockerfile.hbbs" \
  --build-arg "UPSTREAM_VERSION=$TARGET" \
  --build-arg "UPSTREAM_COMMIT=$(manifest_value hbbs_commit)" \
  -t "$NEW_IMAGE" "$RRM_ROOT" || die "docker image build failed; production untouched"

# Copy the version manifest into the manager data dir when the stack is installed.
if [ -d "$RRM_ROOT/data/manager" ] && [ -f "$RRM_ROOT/build/versions.json" ]; then
  cp "$RRM_ROOT/build/versions.json" "$RRM_ROOT/data/manager/versions.json"
fi

# 5. Production switch requires explicit administrator confirmation.
if [ ! -f "$RRM_ROOT/.env" ]; then
  log "no .env found (stack not installed); candidate image $NEW_IMAGE built. Run ./manage.sh install to deploy."
  exit 0
fi
if [ "$ASSUME_YES" != "1" ]; then
  printf 'Deploy candidate %s to production now? (backup exists, auto-rollback on failure) [y/N] ' "$NEW_IMAGE"
  read -r ans
  case "$ans" in y|Y|yes|YES) ;; *) log "deployment cancelled by administrator; candidate image $NEW_IMAGE remains available"; exit 0 ;; esac
fi

log "step 5/5: switching production hbbs to $NEW_IMAGE"
PREV="$(env_get RRM_HBBS_IMAGE)"
env_set RRM_HBBS_IMAGE_PREVIOUS "$PREV"
env_set RRM_HBBS_IMAGE "$NEW_IMAGE"

PORT="$(env_get RRM_API_PORT)"; PORT="${PORT:-18080}"
ok=1
compose up -d hbbs || ok=0
if [ "$ok" = "1" ]; then
  sleep 2
  running="$(docker inspect -f '{{.State.Running}}' rrm-hbbs 2>/dev/null || echo false)"
  [ "$running" = "true" ] || ok=0
fi
if [ "$ok" = "1" ]; then
  wait_hbbs_port 21116 || ok=0
fi
if [ "$ok" = "1" ]; then
  curl -fsS --max-time 3 "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1 || ok=0
fi

if [ "$ok" != "1" ]; then
  warn "health check failed after switching to $NEW_IMAGE - rolling back to $PREV"
  env_set RRM_HBBS_IMAGE "$PREV"
  env_set RRM_HBBS_IMAGE_PREVIOUS "$NEW_IMAGE"
  compose up -d hbbs || warn "compose up during rollback failed; run ./manage.sh restart manually"
  sleep 2
  if wait_hbbs_port 21116; then
    warn "auto-rollback succeeded; production is running previous image $PREV"
  else
    warn "auto-rollback health check failed; inspect ./manage.sh logs hbbs immediately"
  fi
  echo "upgrade $(date -u +%Y-%m-%dT%H:%M:%SZ): $PREV -> $TARGET FAILED, rolled back" >> "$RRM_ROOT/backups/upgrade-history.log" 2>/dev/null || true
  exit 1
fi

log "upgrade complete: hbbs now running $NEW_IMAGE (previous: $PREV)"
log "rollback available via: ./manage.sh rollback"
echo "upgrade $(date -u +%Y-%m-%dT%H:%M:%SZ): $PREV -> $NEW_IMAGE OK" >> "$RRM_ROOT/backups/upgrade-history.log" 2>/dev/null || true
