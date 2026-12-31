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

# The db template is created by hbbs on its first run. In a fresh checkout (CI) it does not
# exist yet — generate it with a one-shot hbbs run so the harness is self-sufficient.
DB_TEMPLATE="$RRM_ROOT/upstream/rustdesk-server-$VERSION/db_v2.sqlite3"
if [ ! -f "$DB_TEMPLATE" ]; then
  log "db template missing; generating with one-shot hbbs run"
  tmpl="$(mktemp -d)"
  port="$((30000 + RANDOM % 20000))"
  # Bounded one-shot hbbs run: db_v2.sqlite3 + keypair are created on first start.
  # Foreground `timeout` guarantees this can never hang; background fallback for systems
  # without coreutils timeout.
  if command -v timeout >/dev/null 2>&1; then
    ( cd "$tmpl" && timeout 8 "$HBBS_BIN" -p "$port" >/dev/null 2>&1 ) || true
  else
    ( cd "$tmpl" && "$HBBS_BIN" -p "$port" >/dev/null 2>&1 & BPID=$!; sleep 3; kill "$BPID" >/dev/null 2>&1 ) || true
  fi
  if [ -f "$tmpl/db_v2.sqlite3" ]; then
    cp "$tmpl/db_v2.sqlite3" "$DB_TEMPLATE"
    log "db template generated: $DB_TEMPLATE"
  else
    rm -rf "$tmpl"
    die "db template missing and could not be generated; run scripts/build.sh first"
  fi
  rm -rf "$tmpl"
fi

log "building compatibility harness"
HARNESS_BUILD_LOG="$RRM_ROOT/tests/compatibility/tmp/harness-build.log"
mkdir -p "$RRM_ROOT/tests/compatibility/tmp"
if ! ( cd "$HARNESS_DIR" && cargo build --release 2>&1 | tee "$HARNESS_BUILD_LOG" ); then
  log "harness build FAILED (cargo exit ${PIPESTATUS[0]}); rustc=$(rustc --version 2>/dev/null || echo unknown), cargo=$(cargo --version 2>/dev/null || echo unknown)"
  log "----- harness build log tail (last 60 lines) -----"
  tail -60 "$HARNESS_BUILD_LOG" 2>/dev/null || true
  die "harness build failed"
fi
HARNESS="$CARGO_TARGET_DIR/release/rrm-compat-harness"
[ -x "$HARNESS" ] || die "harness binary missing at $HARNESS"
log "harness built: $HARNESS"

log "running protocol compatibility scenarios (hbbs=$HBBS_BIN)"
# --keep preserves per-scenario tmp dirs (hbbs.log, mock output) for post-mortem in CI.
# Capture harness output to a log file as well, so a panic (exit 101) or a scenario
# failure always leaves a readable trace in the CI log even if stdout is truncated.
HARNESS_LOG="$RRM_ROOT/tests/compatibility/tmp/harness-output.log"
mkdir -p "$RRM_ROOT/tests/compatibility/tmp"
set +e
"$HARNESS" --keep --hbbs "$HBBS_BIN" --db "$DB_TEMPLATE" --manager "$RRM_ROOT/build/relay-manager" 2>&1 | tee "$HARNESS_LOG"
HARNESS_RC=${PIPESTATUS[0]}
set -e
if [ "$HARNESS_RC" -ne 0 ]; then
  log "harness exited with code $HARNESS_RC; last 40 lines of output:"
  tail -40 "$HARNESS_LOG" || true
  # Dump per-scenario hbbs logs for post-mortem.
  for d in "$RRM_ROOT"/tests/compatibility/tmp/*/; do
    [ -f "$d/hbbs.log" ] || continue
    log "----- hbbs.log tail: $d -----"
    tail -15 "$d/hbbs.log" || true
  done
  exit "$HARNESS_RC"
fi
