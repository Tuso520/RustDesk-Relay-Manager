#!/usr/bin/env bash
# Automated test suite for RustDesk Relay Manager.
#
# Usage: scripts/test.sh [--unit] [--perf] [--no-build] [--skip-compat]
#   default     : formatting, go vet, go test -race, python tool tests, blackbox integration + fault,
#                 Rust hook tests and protocol compatibility harness (when upstream + hbbs are built)
#   --unit      : only Go unit tests and python tool tests (fast, no compiled hbbs needed)
#   --perf      : additionally run the performance suite (100 nodes, 10s load)
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

UNIT_ONLY=0
WITH_PERF=0
NO_BUILD=0
SKIP_COMPAT=0
while [ $# -gt 0 ]; do
  case "$1" in
    --unit) UNIT_ONLY=1; shift ;;
    --perf) WITH_PERF=1; shift ;;
    --no-build) NO_BUILD=1; shift ;;
    --skip-compat) SKIP_COMPAT=1; shift ;;
    -h|--help) sed -n '2,10p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

REPORT_DIR="$RRM_ROOT/build/reports"
mkdir -p "$REPORT_DIR"
FAILED=0
SUMMARY=""

run_step() {
  local name="$1"; shift
  log "== ${name} =="
  if "$@"; then
    SUMMARY="${SUMMARY}\n  [PASS] ${name}"
  else
    FAILED=1
    SUMMARY="${SUMMARY}\n  [FAIL] ${name}"
  fi
}

require_cmd go
require_cmd python3

# 1. Go formatting check
gofmt_check() {
  local out
  out="$(cd "$RRM_ROOT/manager" && gofmt -l .)"
  if [ -n "$out" ]; then
    warn "gofmt reports unformatted files:"; echo "$out"; return 1
  fi
}
run_step "gofmt (manager)" gofmt_check

# 2. go vet + race-enabled unit tests
run_step "go vet" bash -c "cd '$RRM_ROOT/manager' && go vet ./..."
run_step "go test -race (unit + API integration)" bash -c "cd '$RRM_ROOT/manager' && go test -race -count=1 ./..."

# 3. Python overlay / script tests
run_step "python tool tests (overlay inject/verify, check-update)" bash -c "cd '$RRM_ROOT' && python3 -m unittest discover -s tests/compatibility -p 'test_overlay.py'"

if [ "$UNIT_ONLY" = "1" ]; then
  printf '%b\n' "$SUMMARY"
  [ "$FAILED" = "0" ] && log "unit test suite passed" || die "unit test suite failed"
  exit "$FAILED"
fi

# 4. Manager binary for black-box tests
if [ "$NO_BUILD" = "0" ]; then
  run_step "build manager binary" bash -c "'$RRM_ROOT/scripts/build.sh' --manager-only >/dev/null"
fi
[ -x "$RRM_ROOT/build/relay-manager" ] || die "build/relay-manager missing; run scripts/build.sh"

# 5. Black-box integration + fault tests (spawn the real binary)
run_step "blackbox integration tests" bash -c "set -o pipefail; cd '$RRM_ROOT/tests' && RRM_BIN='$RRM_ROOT/build/relay-manager' go test -count=1 -v ./integration/ 2>&1 | tee '$REPORT_DIR/integration.log' | grep -E '^(=== RUN|--- |PASS|FAIL|ok)'"
run_step "blackbox fault tests" bash -c "set -o pipefail; cd '$RRM_ROOT/tests' && RRM_BIN='$RRM_ROOT/build/relay-manager' go test -count=1 -v ./fault/ 2>&1 | tee '$REPORT_DIR/fault.log' | grep -E '^(=== RUN|--- |PASS|FAIL|ok)'"

# 6. Performance suite (opt-in)
if [ "$WITH_PERF" = "1" ]; then
  run_step "performance suite (100 nodes, 10s load)" bash -c "set -o pipefail; cd '$RRM_ROOT/tests' && RRM_PERF=1 RRM_BIN='$RRM_ROOT/build/relay-manager' go test -count=1 -v -timeout 180s ./performance/ 2>&1 | tee '$REPORT_DIR/performance.log' | grep -E 'PERF_RESULT|^--- |^ok'"
fi

# 7. Rust hook unit tests + protocol compatibility harness (need upstream tree + patched hbbs)
VERSION="$(cat "$RRM_ROOT/upstream/CURRENT" 2>/dev/null || true)"
UPSTREAM_DIR="$RRM_ROOT/upstream/rustdesk-server-${VERSION:-none}"
HBBS_CANDIDATE=""
for cand in "$RRM_ROOT/build/hbbs" "$UPSTREAM_DIR/target/release/hbbs" "$UPSTREAM_DIR/target/debug/hbbs"; do
  if [ -n "$VERSION" ] && [ -x "$cand" ]; then HBBS_CANDIDATE="$cand"; break; fi
done
if [ "$SKIP_COMPAT" = "1" ]; then
  log "compatibility tests skipped (--skip-compat)"
elif [ -n "$HBBS_CANDIDATE" ] && [ -d "$UPSTREAM_DIR/.git" ]; then
  run_step "Rust hook unit tests" bash -c "cd '$UPSTREAM_DIR' && cargo test --lib relay_hook --locked --quiet > '$REPORT_DIR/hook-tests.log' 2>&1; rc=\$?; grep -E 'test result|FAILED|panicked' '$REPORT_DIR/hook-tests.log' | tail -5; exit \$rc"
  run_step "overlay static audit" bash -c "python3 '$RRM_ROOT/overlay/verify.py' audit --upstream '$UPSTREAM_DIR' --report '$REPORT_DIR/verify-audit.json'"
  run_step "protocol compatibility harness" bash -c "set -o pipefail; '$RRM_ROOT/tests/compatibility/run.sh' 2>&1 | tee '$REPORT_DIR/compatibility.log'"
else
  log "compatibility tests skipped: patched hbbs not built yet (run scripts/build.sh)"
  SUMMARY="${SUMMARY}\n  [SKIP] protocol compatibility harness (hbbs not built in this environment)"
fi

printf '%b\n' "$SUMMARY"
if [ "$FAILED" = "0" ]; then
  log "all executed test steps passed"
else
  die "one or more test steps failed"
fi
