#!/usr/bin/env bash
# Fetch a clean official rustdesk-server source tree at a pinned release tag into upstream/.
# The official source is an upstream dependency and is never committed to this repository.
#
# Usage: scripts/fetch-upstream.sh [--version <tag>] [--force]
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

UPSTREAM_REPO="https://github.com/rustdesk/rustdesk-server.git"
VERSION=""
FORCE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:-}"; shift 2 ;;
    --force) FORCE=1; shift ;;
    -h|--help) echo "usage: $0 [--version <tag>] [--force]"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

if [ -z "$VERSION" ]; then
  log "determining latest official stable release..."
  VERSION="$(python3 "$RRM_ROOT/scripts/check-update.py" --latest-version)" || die "could not determine the latest release; pass --version <tag>"
fi

mkdir -p "$RRM_ROOT/upstream"
DIR="$RRM_ROOT/upstream/rustdesk-server-$VERSION"

if [ -d "$DIR/.git" ] && [ "$FORCE" = "0" ]; then
  log "upstream $VERSION already present: $DIR"
  echo "$VERSION" > "$RRM_ROOT/upstream/CURRENT"
  exit 0
fi
if [ -d "$DIR" ]; then
  warn "removing existing upstream directory (--force): $DIR"
  rm -rf "$DIR"
fi

log "cloning official rustdesk-server @ $VERSION (shallow, submodules pinned)"
git clone --depth 1 --branch "$VERSION" --recurse-submodules --shallow-submodules "$UPSTREAM_REPO" "$DIR" >/dev/null 2>&1 || die "git clone failed for tag $VERSION"

# Verify the checkout against the compatibility matrix when the version is known.
python3 - "$RRM_ROOT" "$DIR" "$VERSION" <<'PY'
import json, os, subprocess, sys
root, up, ver = sys.argv[1], sys.argv[2], sys.argv[3]
compat = json.load(open(os.path.join(root, "overlay", "compatibility.json")))
entry = next((e for e in compat.get("upstreams", []) if e.get("version") == ver), None)
head = subprocess.check_output(["git", "-C", up, "rev-parse", "HEAD"]).decode().strip()
sub = subprocess.check_output(["git", "-C", os.path.join(up, "libs/hbb_common"), "rev-parse", "HEAD"]).decode().strip()
print(f"[rrm] upstream HEAD={head} hbb_common={sub}")
if entry:
    if head != entry["commit"]:
        print(f"[rrm] ERROR: commit mismatch for tag {ver}: expected {entry['commit']}", file=sys.stderr); sys.exit(1)
    exp_sub = entry.get("submodules", {}).get("libs/hbb_common")
    if exp_sub and sub != exp_sub:
        print(f"[rrm] ERROR: submodule mismatch: expected {exp_sub}", file=sys.stderr); sys.exit(1)
    print(f"[rrm] verified against compatibility matrix: {ver} ({entry.get('status')})")
else:
    print(f"[rrm] WARNING: {ver} has no compatibility entry; it can only be built as an unverified candidate")
PY

echo "$VERSION" > "$RRM_ROOT/upstream/CURRENT"
log "upstream source ready: $DIR"
