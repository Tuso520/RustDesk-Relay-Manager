#!/usr/bin/env bash
# Build the Go Relay Manager and the patched official hbbs binary.
#
# Flow for hbbs: official source (pinned tag) -> overlay inject -> static audit ->
#                 hook unit tests -> cargo build -> build/hbbs + build/versions.json
#
# Usage: scripts/build.sh [--debug] [--manager-only] [--hbbs-only] [--version <tag>]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

DEBUG=0
MANAGER_ONLY=0
HBBS_ONLY=0
VERSION=""
while [ $# -gt 0 ]; do
  case "$1" in
    --debug) DEBUG=1; shift ;;
    --manager-only) MANAGER_ONLY=1; shift ;;
    --hbbs-only) HBBS_ONLY=1; shift ;;
    --version) VERSION="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,9p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

mkdir -p "$RRM_ROOT/build/reports"

MANAGER_VERSION="$(grep -E '^\s*Version\s*=' "$RRM_ROOT/manager/internal/version/version.go" | head -1 | sed -E 's/.*"([^"]+)".*/\1/')"
HOOK_VERSION="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["hook_version"])' "$RRM_ROOT/overlay/compatibility.json")"
OVERLAY_VERSION="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["overlay_version"])' "$RRM_ROOT/overlay/compatibility.json")"
BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
GIT_COMMIT="$(git -C "$RRM_ROOT" rev-parse --short HEAD 2>/dev/null || echo dev)"

if [ "$HBBS_ONLY" = "0" ]; then
  require_cmd go
  log "building Go relay-manager $MANAGER_VERSION ($GIT_COMMIT)"
  ( cd "$RRM_ROOT/manager" && CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/rustdesk-relay-manager/manager/internal/version.Version=${MANAGER_VERSION} -X github.com/rustdesk-relay-manager/manager/internal/version.Commit=${GIT_COMMIT} -X github.com/rustdesk-relay-manager/manager/internal/version.BuildTime=${BUILD_TIME}" \
      -o "$RRM_ROOT/build/relay-manager" ./cmd/relay-manager )
  ls -lh "$RRM_ROOT/build/relay-manager" | awk '{print "  binary:", $9, $5}'
fi

if [ "$MANAGER_ONLY" = "0" ]; then
  require_cmd cargo
  if [ -z "$VERSION" ]; then
    if [ -f "$RRM_ROOT/upstream/CURRENT" ]; then
      VERSION="$(cat "$RRM_ROOT/upstream/CURRENT")"
    else
      VERSION="$(python3 - "$RRM_ROOT/overlay/compatibility.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
verified = [e["version"] for e in d["upstreams"] if e.get("status") == "verified"]
print(sorted(verified)[-1] if verified else "")
PY
)"
    fi
  fi
  [ -n "$VERSION" ] || die "no upstream version known; pass --version <tag>"
  DIR="$RRM_ROOT/upstream/rustdesk-server-$VERSION"
  if [ ! -d "$DIR/.git" ]; then
    "$RRM_ROOT/scripts/fetch-upstream.sh" --version "$VERSION"
  fi

  log "injecting overlay into upstream $VERSION"
  python3 "$RRM_ROOT/overlay/inject.py" apply --upstream "$DIR" --report "$RRM_ROOT/build/reports/overlay-$VERSION.json"

  log "auditing modified source scope"
  python3 "$RRM_ROOT/overlay/verify.py" audit --upstream "$DIR" --report "$RRM_ROOT/build/reports/verify-$VERSION.json" --json >/dev/null \
    || die "overlay audit failed - see build/reports/verify-$VERSION.json"

  log "running Rust hook unit tests"
  ( cd "$DIR" && cargo test --lib relay_hook --locked --quiet ) || die "hook unit tests failed"

  PROFILE="release"
  PROFILE_FLAGS="--release"
  if [ "$DEBUG" = "1" ]; then PROFILE="debug"; PROFILE_FLAGS=""; fi
  log "compiling patched hbbs ($PROFILE) - this can take several minutes"
  ( cd "$DIR" && cargo build --bin hbbs --locked $PROFILE_FLAGS --quiet )

  cp "$DIR/target/$PROFILE/hbbs" "$RRM_ROOT/build/hbbs"
  chmod 755 "$RRM_ROOT/build/hbbs"
  HBBS_SHA="$(shasum -a 256 "$RRM_ROOT/build/hbbs" | awk '{print $1}')"
  HBBS_SIZE="$(wc -c < "$RRM_ROOT/build/hbbs" | tr -d ' ')"

  python3 - "$RRM_ROOT" "$VERSION" "$PROFILE" "$HBBS_SHA" "$BUILD_TIME" "$MANAGER_VERSION" "$GIT_COMMIT" "$HOOK_VERSION" "$OVERLAY_VERSION" <<'PY'
import json, os, sys
root, version, profile, sha, built_at, mgr_ver, commit, hook_ver, overlay_ver = sys.argv[1:10]
compat = json.load(open(os.path.join(root, "overlay", "compatibility.json")))
entry = next((e for e in compat.get("upstreams", []) if e.get("version") == version), None)
candidate = entry is None or entry.get("status") != "verified"
manifest = {
    "manager_version": mgr_ver,
    "manager_commit": commit,
    "manager_build_time": built_at,
    "hook_version": hook_ver,
    "hook_api_version": compat.get("hook_api_version", "1"),
    "overlay_version": overlay_ver,
    "hbbs_version": version,
    "hbbs_tag": version,
    "hbbs_commit": (entry or {}).get("commit", ""),
    "hbbs_submodule_commit": (entry or {}).get("submodules", {}).get("libs/hbb_common", ""),
    "hbbs_built_at": built_at,
    "hbbs_binary_sha256": sha,
    "hbbs_profile": profile,
    "compatibility_status": "candidate" if candidate else "verified",
    "built_at": built_at,
}
path = os.path.join(root, "build", "versions.json")
old = {}
if os.path.exists(path):
    try:
        old = json.load(open(path))
    except Exception:
        old = {}
old.update(manifest)
json.dump(old, open(path, "w"), indent=2)
print(json.dumps(old, indent=2))
PY
  log "hbbs built: build/hbbs ($VERSION, $PROFILE, $HBBS_SIZE bytes, sha256 ${HBBS_SHA:0:16}...)"
  log "versions manifest: build/versions.json"

  # Generate the db_v2.sqlite3 template required by tests/compatibility/run.sh: hbbs only
  # creates it on first run, which never happens in a fresh CI checkout. One-shot run in a
  # temp dir, copy the database into the upstream tree (idempotent).
  if [ ! -f "$RRM_ROOT/upstream/rustdesk-server-$VERSION/db_v2.sqlite3" ]; then
    log "generating db_v2.sqlite3 template (one-shot hbbs run)"
tmpl="$(mktemp -d)"
  port="$((30000 + RANDOM % 20000))"
  # Bounded one-shot hbbs run: db_v2.sqlite3 + keypair are created on first start.
  # Foreground `timeout` guarantees this can never hang; background fallback for systems
  # without coreutils timeout.
  if command -v timeout >/dev/null 2>&1; then
    ( cd "$tmpl" && timeout 8 "$RRM_ROOT/build/hbbs" -p "$port" >/dev/null 2>&1 ) || true
  else
    ( cd "$tmpl" && "$RRM_ROOT/build/hbbs" -p "$port" >/dev/null 2>&1 & BPID=$!; sleep 3; kill "$BPID" >/dev/null 2>&1 ) || true
  fi
    if [ -f "$tmpl/db_v2.sqlite3" ]; then
      cp "$tmpl/db_v2.sqlite3" "$RRM_ROOT/upstream/rustdesk-server-$VERSION/db_v2.sqlite3"
      log "db template: upstream/rustdesk-server-$VERSION/db_v2.sqlite3"
    else
      warn "could not generate db template automatically (tests/compatibility/run.sh needs it)"
    fi
    rm -rf "$tmpl"
  fi
fi

log "build finished"
