#!/usr/bin/env bash
# Shared helpers for RustDesk Relay Manager scripts.
set -euo pipefail

RRM_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Use workspace-local toolchains when present (development sandbox), otherwise PATH.
if [ -x "$RRM_ROOT/.tools/go/bin/go" ]; then
  export PATH="$RRM_ROOT/.tools/go/bin:$PATH"
  export GOPATH="${GOPATH:-$RRM_ROOT/.tools/gopath}"
  export GOMODCACHE="${GOMODCACHE:-$RRM_ROOT/.tools/gopath/pkg/mod}"
  export GOCACHE="${GOCACHE:-$RRM_ROOT/.tools/gocache}"
fi
if [ -x "$RRM_ROOT/.tools/cargo/bin/cargo" ]; then
  export CARGO_HOME="${CARGO_HOME:-$RRM_ROOT/.tools/cargo}"
  export RUSTUP_HOME="${RUSTUP_HOME:-$RRM_ROOT/.tools/rustup}"
  export PATH="$RRM_ROOT/.tools/cargo/bin:$PATH"
fi

log()  { printf '\033[1;34m[rrm]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[rrm]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[rrm]\033[0m %s\n' "$*" >&2; exit 1; }

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

# Reads a scalar value from build/versions.json (empty when missing).
manifest_value() {
  local key="$1" file="${2:-$RRM_ROOT/build/versions.json}"
  [ -f "$file" ] || return 0
  python3 - "$file" "$key" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1]))
    v = data.get(sys.argv[2], "")
    print("" if v is None else v)
except Exception:
    pass
PY
}

# --- Docker Compose / .env helpers -----------------------------------------------------

compose() {
  docker compose -f "$RRM_ROOT/deploy/docker-compose.yml" --env-file "$RRM_ROOT/.env" -p rrm "$@"
}

env_get() {
  local key="$1"
  [ -f "$RRM_ROOT/.env" ] || return 0
  python3 - "$RRM_ROOT/.env" "$key" <<'PY'
import sys
key, val = sys.argv[2], ""
for line in open(sys.argv[1], encoding="utf-8"):
    line = line.rstrip("\n")
    if line.startswith(key + "="):
        val = line.split("=", 1)[1].strip().strip('"').strip("'")
print(val)
PY
}

env_set() {
  local key="$1" val="$2"
  python3 - "$RRM_ROOT/.env" "$key" "$val" <<'PY'
import os, sys
path, key, val = sys.argv[1], sys.argv[2], sys.argv[3]
lines = []
if os.path.exists(path):
    lines = open(path, encoding="utf-8").read().splitlines()
out, replaced = [], False
for line in lines:
    if line.startswith(key + "="):
        out.append(f"{key}={val}")
        replaced = True
    else:
        out.append(line)
if not replaced:
    out.append(f"{key}={val}")
open(path, "w", encoding="utf-8").write("\n".join(out) + "\n")
PY
  chmod 600 "$RRM_ROOT/.env" 2>/dev/null || true
}

env_del() {
  local key="$1"
  [ -f "$RRM_ROOT/.env" ] || return 0
  python3 - "$RRM_ROOT/.env" "$key" <<'PY'
import sys
path, key = sys.argv[1], sys.argv[2]
lines = [l for l in open(path, encoding="utf-8").read().splitlines() if not l.startswith(key + "=")]
open(path, "w", encoding="utf-8").write("\n".join(lines) + "\n")
PY
}

wait_manager_ready() {
  local port="${1:-18080}" i
  for i in $(seq 1 30); do
    if curl -fsS --max-time 2 "http://127.0.0.1:${port}/readyz" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  return 1
}

wait_hbbs_port() {
  local port="${1:-21116}" i
  for i in $(seq 1 30); do
    if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then return 0; fi
    sleep 1
  done
  return 1
}
