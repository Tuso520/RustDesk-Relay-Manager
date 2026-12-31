#!/usr/bin/env bash
# Protocol-level compatibility test: fake RustDesk peers <-> patched hbbs <-> hook <-> manager.
#
# Requires: upstream source at upstream/rustdesk-server-<ver> (scripts/fetch-upstream.sh),
#           patched hbbs binary (scripts/build.sh) and build/relay-manager.
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/../../scripts" && pwd)/common.sh"

VERSION="$(cat "$RRM_ROOT/upstream/CURRENT" 2>/dev/null || true)"
[ -n "$VERSION" ] || die "upstream/CURRENT missing; run scripts/fetch-upstream.sh"

HARNESS_DIR="$RRM_ROOT/tests/compatibility/harness"
CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$RRM_ROOT/upstream/rustdesk-server-$VERSION/target}"
export CARGO_TARGET_DIR

HBBS_BIN="${RRM_HBBS_BIN:-}"
if [ -z "$HBBS_BIN" ]; then
  for cand in "$RRM_ROOT/build/hbbs" "$CARGO_TARGET_DIR/release/hbbs" "$CARGO_TARGET_DIR/debug/hbbs"; do
    if [ -x "$cand" ]; then HBBS_BIN="$cand"; break; fi
  done
fi
[ -n "$HBBS_BIN" ] && [ -x "$HBBS_BIN" ] || die "patched hbbs binary not found; run scripts/build.sh first"
[ -x "$RRM_ROOT/build/relay-manager" ] || die "build/relay-manager not found; run scripts/build.sh --manager-only"
[ -f "$RRM_ROOT/upstream/rustdesk-server-$VERSION/db_v2.sqlite3" ] || die "db template missing in upstream tree"

log "building compatibility harness"
( cd "$HARNESS_DIR" && cargo build --release --quiet )
HARNESS="$CARGO_TARGET_DIR/release/rrm-compat-harness"
[ -x "$HARNESS" ] || die "harness binary missing at $HARNESS"

log "running protocol compatibility scenarios (hbbs=$HBBS_BIN)"
"$HARNESS" --hbbs "$HBBS_BIN" --db "$RRM_ROOT/upstream/rustdesk-server-$VERSION/db_v2.sqlite3" --manager "$RRM_ROOT/build/relay-manager"
