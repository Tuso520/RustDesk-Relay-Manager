#!/usr/bin/env python3
"""Overlay injection tool for RustDesk Relay Manager (Python 3, stdlib only).

Applies the minimal Rust hook overlay to a clean official rustdesk-server source tree:

    python3 overlay/inject.py apply  --upstream <dir> [--allow-unknown] [--json]
    python3 overlay/inject.py check  --upstream <dir>
    python3 overlay/inject.py status --upstream <dir>
    python3 overlay/inject.py list

Strategy (per project spec):
  1. Verify the upstream version, commit and pristine file hashes against compatibility.json.
  2. Prefer the reviewable Git patch (`overlay/patches/<version>.patch`) via `git apply`.
  3. If the patch cannot be applied (or the version is unknown and --allow-unknown is given),
     fall back to controlled, structure-anchored source edits (no line numbers, no broad
     regex rewrites, never whole-file replacement).
  4. Copy `overlay/relay_hook.rs` into `src/relay_hook.rs`.
  5. Re-check post-conditions; roll back on any failure. Idempotent on already-injected trees.

Exit codes: 0 ok / already injected, 2 verification failure, 3 unsupported version,
4 injection failure, 5 usage error.
"""
from __future__ import annotations

import argparse
import datetime as _dt
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))


class ToolError(Exception):
    """Failure with a specific process exit code."""

    def __init__(self, message: str, code: int = 2):
        super().__init__(message)
        self.code = code
MARK_BEGIN = "// RRM_HOOK_BEGIN"
MARK_END = "// RRM_HOOK_END"
MODULE_DECL = "pub mod relay_hook;"
HOOK_REL = "src/relay_hook.rs"


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def load_compat(overlay_dir: str) -> dict:
    with open(os.path.join(overlay_dir, "compatibility.json"), "r", encoding="utf-8") as f:
        return json.load(f)


def detect_version(upstream: str) -> str:
    cargo = os.path.join(upstream, "Cargo.toml")
    if not os.path.isfile(cargo):
        raise SystemExit("error: %s is not a rustdesk-server source tree (Cargo.toml missing)" % upstream)
    with open(cargo, "r", encoding="utf-8") as f:
        for line in f:
            m = re.match(r'^\s*version\s*=\s*"([^"]+)"\s*$', line)
            if m:
                return m.group(1)
    raise SystemExit("error: could not read version from Cargo.toml")


def git_available() -> bool:
    return shutil.which("git") is not None


def git_out(upstream: str, *args: str) -> str | None:
    try:
        res = subprocess.run(["git", "-C", upstream, *args], capture_output=True, text=True, timeout=60)
        if res.returncode != 0:
            return None
        return res.stdout.strip()
    except Exception:
        return None


def find_entry(compat: dict, version: str) -> dict | None:
    for entry in compat.get("upstreams", []):
        if entry.get("version") == version:
            return entry
    return None


def read_text(path: str) -> str:
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def write_text(path: str, text: str) -> None:
    tmp = path + ".rrm.tmp"
    with open(tmp, "w", encoding="utf-8", newline="") as f:
        f.write(text)
    os.replace(tmp, path)


def injection_state(upstream: str, overlay_dir: str) -> dict:
    lib = read_text(os.path.join(upstream, "src/lib.rs"))
    server = read_text(os.path.join(upstream, "src/rendezvous_server.rs"))
    hook_path = os.path.join(upstream, HOOK_REL)
    hook_exists = os.path.isfile(hook_path)
    same_hook = False
    if hook_exists:
        same_hook = sha256_file(hook_path) == sha256_file(os.path.join(overlay_dir, "relay_hook.rs"))
    return {
        "module_decl": lib.count(MODULE_DECL),
        "markers_begin": server.count(MARK_BEGIN),
        "markers_end": server.count(MARK_END),
        "hook_file": hook_exists,
        "hook_matches_overlay": same_hook,
    }


def fully_injected(state: dict) -> bool:
    return state["module_decl"] == 1 and state["markers_begin"] == 2 and state["markers_end"] == 2 and state["hook_file"] and state["hook_matches_overlay"]


def partially_injected(state: dict) -> bool:
    any_set = state["module_decl"] > 0 or state["markers_begin"] > 0 or state["markers_end"] > 0 or state["hook_file"]
    return any_set and not fully_injected(state)


# ---------------------------------------------------------------------------------------
# Structural (anchor based) edits
# ---------------------------------------------------------------------------------------

def _line_indent(line: str) -> str:
    return line[: len(line) - len(line.lstrip(" \t"))]


def structural_edit_lib(lib: str) -> str:
    lines = lib.splitlines(keepends=True)
    decl_idx = None
    for i, line in enumerate(lines):
        if line.strip() == "mod version;":
            decl_idx = i
            break
    if decl_idx is None:
        raise RuntimeError("anchor 'mod version;' not found in src/lib.rs")
    if any(l.strip() == MODULE_DECL for l in lines):
        raise RuntimeError("src/lib.rs already contains the relay_hook module declaration")
    indent = _line_indent(lines[decl_idx])
    if not lines[decl_idx].endswith("\n"):
        lines[decl_idx] += "\n"
    lines.insert(decl_idx + 1, f"{indent}{MODULE_DECL}\n")
    return "".join(lines)


def _function_span(text: str, signature: str) -> tuple[int, int]:
    """Return the (start, end) character span of the function whose signature contains
    `signature`, using brace balancing that ignores strings and comments."""
    idx = text.find(signature)
    if idx < 0:
        raise RuntimeError(f"function signature not found: {signature}")
    brace_open = text.find("{", idx)
    if brace_open < 0:
        raise RuntimeError(f"opening brace not found for {signature}")
    i = brace_open
    depth = 0
    n = len(text)
    in_line_comment = False
    in_block_comment = False
    in_string = False
    escape = False
    while i < n:
        c = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if in_line_comment:
            if c == "\n":
                in_line_comment = False
        elif in_block_comment:
            if c == "*" and nxt == "/":
                in_block_comment = False
                i += 1
        elif in_string:
            if escape:
                escape = False
            elif c == "\\":
                escape = True
            elif c == '"':
                in_string = False
        else:
            if c == "/" and nxt == "/":
                in_line_comment = True
                i += 1
            elif c == "/" and nxt == "*":
                in_block_comment = True
                i += 1
            elif c == '"':
                in_string = True
            elif c == "{":
                depth += 1
            elif c == "}":
                depth -= 1
                if depth == 0:
                    return idx, i + 1
        i += 1
    raise RuntimeError(f"unbalanced braces while scanning {signature}")


def _find_statement(text: str, start: int, end: int, statement: str) -> tuple[int, int]:
    """Locate a full-line statement inside [start, end) and return its (line_start, line_end)."""
    segment = text[start:end]
    matches = [m.start() for m in re.finditer(r"(?m)^[ \t]*" + re.escape(statement) + r"[ \t]*$", segment)]
    if len(matches) != 1:
        raise RuntimeError(f"expected exactly one occurrence of anchor statement ({len(matches)} found): {statement}")
    s = start + matches[0]
    line_start = text.rfind("\n", 0, s) + 1
    line_end = text.find("\n", s)
    if line_end < 0:
        line_end = len(text)
    else:
        line_end += 1
    return line_start, line_end


def structural_edit_server(server: str) -> str:
    # Site 1: inside handle_punch_hole_request.
    fn_start, fn_end = _function_span(server, "async fn handle_punch_hole_request(")
    stmt1 = "let mut relay_server = self.get_relay_server(addr.ip(), peer_addr.ip());"
    ls, le = _find_statement(server, fn_start, fn_end, stmt1)
    indent = _line_indent(server[ls:le])
    official1 = f"{indent}let official_relay = self.get_relay_server(addr.ip(), peer_addr.ip());\n"
    block1 = (
        official1
        + f"{indent}{MARK_BEGIN}: smart relay scheduling via external Relay Manager (fail-open to official)\n"
        + _hook_block("let mut relay_server", ["addr.ip()", "peer_addr.ip()"], indent)
        + f"\n{indent}{MARK_END}\n"
    )
    # _hook_block builds "<indent>let mut relay_server = crate::relay_hook::select_relay(" with lhs prefix
    server = server[:ls] + block1 + server[le:]

    # Recompute span for site 2 (offsets shifted).
    # Site 2: RelayResponse arm guard.
    fn_start, fn_end = _function_span(server, "async fn handle_tcp(")
    stmt2 = "rr.relay_server = self.get_relay_server(addr.ip(), addr_b.ip());"
    ls, le = _find_statement(server, fn_start, fn_end, stmt2)
    # Verify the guard immediately above the statement.
    prefix = server[:ls].rstrip("\n").splitlines()
    if not prefix or prefix[-1].strip() != "} else if rr.relay_server == self.inner.local_ip {":
        raise RuntimeError("RelayResponse call-site guard not found before anchor statement")
    indent = _line_indent(server[ls:le])
    official2 = f"{indent}let official_relay = self.get_relay_server(addr.ip(), addr_b.ip());\n"
    block2 = (
        official2
        + f"{indent}{MARK_BEGIN}: smart relay scheduling via external Relay Manager (fail-open to official)\n"
        + _hook_block("rr.relay_server", ["addr.ip()", "addr_b.ip()"], indent)
        + f"\n{indent}{MARK_END}\n"
    )
    server = server[:ls] + block2 + server[le:]
    return server


def _hook_block(statement_prefix: str, args: list[str], indent: str) -> str:
    lines = [
        f"{indent}{statement_prefix} = crate::relay_hook::select_relay(",
        f"{indent}    official_relay,",
        f"{indent}    {args[0]},",
        f"{indent}    {args[1]},",
        f"{indent}    self.relay_servers0.as_slice(),",
        f"{indent}    &self.inner.local_ip,",
        f"{indent})",
        f"{indent}.await;",
    ]
    return "\n".join(lines)


# ---------------------------------------------------------------------------------------
# Commands
# ---------------------------------------------------------------------------------------

def verify_upstream(upstream: str, entry: dict | None, allow_unknown: bool, compat: dict) -> dict:
    version = detect_version(upstream)
    report = {"upstream_version": version, "commit": None, "submodule_commit": None, "candidate": False}
    if entry is None:
        if not allow_unknown:
            raise ToolError(
                "no verified compatibility entry for upstream version %s.\n"
                "Run the adaptation workflow (docs/upgrade.md) or re-run with --allow-unknown to produce an\n"
                "unverified candidate build that must pass verify + full tests before release." % version,
                code=3,
            )
        report["candidate"] = True
        return report
    commit = None
    if os.path.isdir(os.path.join(upstream, ".git")) and git_available():
        commit = git_out(upstream, "rev-parse", "HEAD")
        if commit and commit != entry["commit"]:
            raise ToolError(f"upstream commit mismatch: got {commit}, expected {entry['commit']} (tag {entry['tag']})", code=2)
        sub = git_out(upstream, "submodule", "status", "libs/hbb_common")
        if sub:
            parts = sub.split()
            sub_sha = parts[0].lstrip("+-")
            expected_sub = entry.get("submodules", {}).get("libs/hbb_common")
            if expected_sub and sub_sha != expected_sub:
                raise ToolError(f"submodule libs/hbb_common mismatch: got {sub_sha}, expected {expected_sub}", code=2)
            report["submodule_commit"] = sub_sha
    report["commit"] = commit
    for rel, expected in entry.get("pristine_sha256", {}).items():
        cur = sha256_file(os.path.join(upstream, rel))
        if cur != expected:
            raise ToolError(f"pristine hash mismatch for {rel}: got {cur}, expected {expected}; source tree is not the expected release", code=2)
    return report


def cmd_check(args) -> int:
    overlay_dir = args.overlay or HERE
    compat = load_compat(overlay_dir)
    upstream = os.path.abspath(args.upstream)
    version = detect_version(upstream)
    entry = find_entry(compat, version)
    state = injection_state(upstream, overlay_dir)
    result = {
        "upstream_version": version,
        "known": entry is not None,
        "status": entry.get("status") if entry else "unknown",
        "injection": state,
        "injected": fully_injected(state),
        "partial": partially_injected(state),
    }
    if args.json:
        print(json.dumps(result, indent=2))
    else:
        print(f"upstream version : {version} ({'known/' + entry['status'] if entry else 'unknown - needs adaptation'})")
        print(f"injected         : {result['injected']}  partial={result['partial']}")
        print(f"module decl      : {state['module_decl']}  hook markers: {state['markers_begin']}/{state['markers_end']}  hook file: {state['hook_file']} (matches overlay: {state['hook_matches_overlay']})")
    if result["partial"]:
        return 2
    if not result["known"] and version:
        return 3 if args.strict else 0
    return 0


def cmd_list(args) -> int:
    compat = load_compat(args.overlay or HERE)
    print(f"hook {compat['hook_version']} / api v{compat['hook_api_version']} / overlay {compat['overlay_version']}")
    for e in compat.get("upstreams", []):
        print(f"  {e['version']:<8} tag={e['tag']:<8} commit={e['commit'][:12]} status={e['status']} verified_with={e.get('verified_with', '')}")
    return 0


def cmd_status(args) -> int:
    overlay_dir = args.overlay or HERE
    upstream = os.path.abspath(args.upstream)
    state = injection_state(upstream, overlay_dir)
    print(json.dumps({"upstream_version": detect_version(upstream), "injection": state, "injected": fully_injected(state), "partial": partially_injected(state)}, indent=2))
    return 0


def _try_git_patch(upstream: str, patch_path: str) -> bool:
    if not git_available() or not os.path.isfile(patch_path):
        return False
    res = subprocess.run(["git", "-C", upstream, "apply", "--check", patch_path], capture_output=True, text=True)
    if res.returncode != 0:
        return False
    res = subprocess.run(["git", "-C", upstream, "apply", patch_path], capture_output=True, text=True)
    return res.returncode == 0


def cmd_apply(args) -> int:
    overlay_dir = os.path.abspath(args.overlay or HERE)
    upstream = os.path.abspath(args.upstream)
    compat = load_compat(overlay_dir)
    version = detect_version(upstream)
    entry = find_entry(compat, version)

    state = injection_state(upstream, overlay_dir)
    if fully_injected(state):
        report = {"ok": True, "result": "already_injected", "upstream_version": version, "candidate": entry is None}
        print(json.dumps(report, indent=2) if args.json else f"already injected (idempotent): {upstream} [{version}]")
        return 0
    if partially_injected(state):
        print("error: upstream tree is partially injected; restore a clean official checkout and retry", file=sys.stderr)
        return 2

    vreport = verify_upstream(upstream, entry, args.allow_unknown, compat)
    candidate = vreport["candidate"]

    lib_path = os.path.join(upstream, "src/lib.rs")
    server_path = os.path.join(upstream, "src/rendezvous_server.rs")
    orig_lib = read_text(lib_path)
    orig_server = read_text(server_path)
    method = None
    try:
        if entry is not None and not args.no_patch:
            patch_path = os.path.join(overlay_dir, entry.get("patch", ""))
            if os.path.isfile(patch_path) and sha256_file(patch_path) == entry.get("patch_sha256"):
                if _try_git_patch(upstream, patch_path):
                    method = "git-patch"
                else:
                    print("note: git patch did not apply cleanly; falling back to anchored structural injection", file=sys.stderr)
            elif os.path.isfile(patch_path):
                print("warning: patch file hash does not match compatibility.json; using structural injection", file=sys.stderr)
        if method is None:
            write_text(lib_path, structural_edit_lib(orig_lib))
            write_text(server_path, structural_edit_server(orig_server))
            method = "structural-anchors"
        # Copy the hook module (single source of truth: overlay/relay_hook.rs).
        shutil.copyfile(os.path.join(overlay_dir, "relay_hook.rs"), os.path.join(upstream, HOOK_REL))
        state = injection_state(upstream, overlay_dir)
        if not fully_injected(state):
            raise RuntimeError(f"post-injection check failed: {state}")
    except Exception as exc:  # roll back on any failure
        write_text(lib_path, orig_lib)
        write_text(server_path, orig_server)
        hook_path = os.path.join(upstream, HOOK_REL)
        if os.path.isfile(hook_path):
            os.remove(hook_path)
        print(f"error: injection failed and was rolled back: {exc}", file=sys.stderr)
        return 4

    report = {
        "ok": True,
        "result": "injected",
        "method": method,
        "candidate": candidate,
        "upstream_version": version,
        "upstream_commit": vreport.get("commit") or (entry or {}).get("commit"),
        "submodule_commit": vreport.get("submodule_commit") or (entry or {}).get("submodules", {}).get("libs/hbb_common"),
        "hook_version": compat["hook_version"],
        "hook_sha256": sha256_file(os.path.join(upstream, HOOK_REL)),
        "patch_sha256": (entry or {}).get("patch_sha256"),
        "files": ["src/lib.rs", "src/rendezvous_server.rs", "src/relay_hook.rs"],
        "timestamp": _dt.datetime.now(_dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }
    if args.report:
        os.makedirs(os.path.dirname(os.path.abspath(args.report)), exist_ok=True)
        with open(args.report, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)
    if args.json:
        print(json.dumps(report, indent=2))
    else:
        print(f"injected overlay into {upstream} [{version}] via {method}" + (" (UNVERIFIED CANDIDATE)" if candidate else ""))
    return 0


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="RustDesk Relay Manager overlay injector")
    p.add_argument("--overlay", help="overlay directory (default: directory of this script)")
    sub = p.add_subparsers(dest="cmd", required=True)

    a = sub.add_parser("apply", help="verify upstream and inject the hook overlay")
    a.add_argument("--upstream", required=True)
    a.add_argument("--allow-unknown", action="store_true", help="allow injection on a version without a compatibility entry (candidate only)")
    a.add_argument("--no-patch", action="store_true", help="skip git patch and use anchored structural injection")
    a.add_argument("--json", action="store_true")
    a.add_argument("--report", help="write JSON report to this path")
    a.set_defaults(func=cmd_apply)

    c = sub.add_parser("check", help="check upstream version / injection state")
    c.add_argument("--upstream", required=True)
    c.add_argument("--json", action="store_true")
    c.add_argument("--strict", action="store_true", help="return exit code 3 for unknown versions")
    c.set_defaults(func=cmd_check)

    s = sub.add_parser("status", help="show injection state as JSON")
    s.add_argument("--upstream", required=True)
    s.add_argument("--json", action="store_true", help=argparse.SUPPRESS)
    s.set_defaults(func=cmd_status)

    l = sub.add_parser("list", help="list known compatible upstream versions")
    l.set_defaults(func=cmd_list)
    return p


def main() -> int:
    args = build_parser().parse_args()
    try:
        return args.func(args)
    except ToolError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return exc.code
    except SystemExit:
        raise
    except Exception as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 4


if __name__ == "__main__":
    sys.exit(main())
