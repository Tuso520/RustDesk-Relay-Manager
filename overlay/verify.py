#!/usr/bin/env python3
"""Static audit of an injected rustdesk-server tree (Python 3, stdlib only).

    python3 overlay/verify.py audit --upstream <dir> [--overlay <dir>] [--report file] [--json]

Checks
  * injection state: module declaration, exactly two hook blocks, hook module matches overlay
  * whitelist: only src/lib.rs, src/rendezvous_server.rs and src/relay_hook.rs may differ from
    the official release; hbbr, Cargo.toml, Cargo.lock and every other official file are untouched
  * the official `get_relay_server` function body is byte-identical to upstream
  * every changed line belongs to the known minimal hook call-site transformation
  * the hbb_common submodule stays at the pinned commit

Exit codes: 0 audit passed, 2 audit failed, 5 usage error.
"""
from __future__ import annotations

import argparse
import datetime as _dt
import difflib
import json
import os
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import inject as inj  # noqa: E402

ALLOWED_REMOVED = {
    "let mut relay_server = self.get_relay_server(addr.ip(), peer_addr.ip());",
    "rr.relay_server = self.get_relay_server(addr.ip(), addr_b.ip());",
}
ALLOWED_ADDED = {
    "pub mod relay_hook;",
    "let official_relay = self.get_relay_server(addr.ip(), peer_addr.ip());",
    "let official_relay = self.get_relay_server(addr.ip(), addr_b.ip());",
    "// RRM_HOOK_BEGIN: smart relay scheduling via external Relay Manager (fail-open to official)",
    "// RRM_HOOK_END",
    "let mut relay_server = crate::relay_hook::select_relay(",
    "rr.relay_server = crate::relay_hook::select_relay(",
    "official_relay,",
    "addr.ip(),",
    "peer_addr.ip(),",
    "addr_b.ip(),",
    "self.relay_servers0.as_slice(),",
    "&self.inner.local_ip,",
    ")",
    ".await;",
}
EXPECTED_STATS = {
    "src/lib.rs": (0, 1),
    "src/rendezvous_server.rs": (2, 22),
}
FORBIDDEN_FILES = [
    "src/hbbr.rs",
    "src/relay_server.rs",
    "src/main.rs",
    "src/common.rs",
    "src/peer.rs",
    "src/database.rs",
    "src/utils.rs",
    "Cargo.toml",
    "Cargo.lock",
]


def git(upstream: str, *args: str) -> subprocess.CompletedProcess:
    return subprocess.run(["git", "-C", upstream, *args], capture_output=True, text=True)


def git_show(upstream: str, spec: str) -> str | None:
    res = git(upstream, "show", spec)
    return res.stdout if res.returncode == 0 else None


def extract_function(text: str, signature: str) -> str | None:
    try:
        s, e = inj._function_span(text, signature)
        return text[s:e]
    except Exception:
        return None


def diff_stats(old: str, new: str) -> tuple[list[str], list[str]]:
    removed: list[str] = []
    added: list[str] = []
    for line in difflib.unified_diff(old.splitlines(), new.splitlines(), lineterm="", n=0):
        if line.startswith("---") or line.startswith("+++") or line.startswith("@@"):
            continue
        if line.startswith("-"):
            removed.append(line[1:].strip())
        elif line.startswith("+"):
            added.append(line[1:].strip())
    return removed, added


def audit(upstream: str, overlay_dir: str) -> dict:
    compat = inj.load_compat(overlay_dir)
    version = inj.detect_version(upstream)
    entry = inj.find_entry(compat, version)
    whitelist = set(compat.get("whitelist", []))
    ignored_artifacts = set(compat.get("ignored_runtime_artifacts", []))
    checks: list[dict] = []

    def add(name: str, ok: bool, detail: str = "", skipped: bool = False) -> None:
        item = {"name": name, "ok": ok, "detail": detail}
        if skipped:
            item["skipped"] = True
        checks.append(item)

    state = inj.injection_state(upstream, overlay_dir)
    add("module_decl", state["module_decl"] == 1, f"pub mod relay_hook; count={state['module_decl']}")
    add("hook_markers", state["markers_begin"] == 2 and state["markers_end"] == 2, f"begin={state['markers_begin']} end={state['markers_end']}")
    add("hook_file_matches_overlay", state["hook_file"] and state["hook_matches_overlay"], "src/relay_hook.rs == overlay/relay_hook.rs")

    lib_text = inj.read_text(os.path.join(upstream, "src/lib.rs"))
    server_text = inj.read_text(os.path.join(upstream, "src/rendezvous_server.rs"))
    add("hook_call_sites", server_text.count("crate::relay_hook::select_relay(") == 2, f"count={server_text.count('crate::relay_hook::select_relay(')}")
    add("official_call_preserved", server_text.count("self.get_relay_server(addr.ip(), peer_addr.ip())") == 1 and server_text.count("self.get_relay_server(addr.ip(), addr_b.ip())") == 1,
        "official get_relay_server calls remain present as fallback inputs")
    add("no_hook_in_hbbr", "relay_hook" not in inj.read_text(os.path.join(upstream, "src/hbbr.rs")), "hbbr binary never includes the hook")

    has_git = os.path.isdir(os.path.join(upstream, ".git")) and inj.git_available()
    files_changed: list[str] = []
    runtime_artifacts: list[str] = []
    if not has_git:
        add("git_pristine_audit", True, "skipped: no git metadata available; hash/anchor checks only", skipped=True)
        if entry:
            add("version_in_compat_matrix", True, f"{version} status={entry.get('status')}")
        return finalize(checks, version, entry, files_changed, runtime_artifacts)

    # 1. No forbidden official file changed.
    res = git(upstream, "diff", "--name-only", "HEAD", "--", *FORBIDDEN_FILES)
    forbidden_changed = [x for x in res.stdout.splitlines() if x.strip()]
    add("forbidden_files_unchanged", not forbidden_changed, ", ".join(forbidden_changed) or "hbbr, main, peer, Cargo.toml, Cargo.lock untouched")

    # 2. Full changed / untracked file list against the whitelist.
    changed = set(x.strip() for x in git(upstream, "diff", "--name-only", "HEAD").stdout.splitlines() if x.strip())
    untracked = set(x.strip() for x in git(upstream, "ls-files", "--others", "--exclude-standard").stdout.splitlines() if x.strip())
    all_changed = changed | untracked
    violations = sorted(p for p in all_changed if p not in whitelist and p not in ignored_artifacts)
    runtime_artifacts = sorted(p for p in all_changed if p in ignored_artifacts)
    files_changed = sorted(p for p in all_changed if p in whitelist)
    add("whitelist_only", not violations, ", ".join(violations) if violations else f"changed={files_changed}")
    add("hook_file_present", "src/relay_hook.rs" in all_changed, "src/relay_hook.rs added")

    # 3. Line-level audit of the two official files against HEAD.
    for rel, (exp_removed, exp_added) in EXPECTED_STATS.items():
        pristine = git_show(upstream, f"HEAD:{rel}")
        current = inj.read_text(os.path.join(upstream, rel))
        if pristine is None:
            add(f"diff_audit:{rel}", False, "cannot read pristine blob from git HEAD")
            continue
        removed, added = diff_stats(pristine, current)
        bad_removed = [l for l in removed if l not in ALLOWED_REMOVED]
        bad_added = [l for l in added if l not in ALLOWED_ADDED]
        stats_ok = len(removed) == exp_removed and len(added) == exp_added
        detail = f"removed={len(removed)}/{exp_removed} added={len(added)}/{exp_added}"
        if bad_removed or bad_added or not stats_ok:
            detail += f" unexpected_removed={bad_removed[:3]} unexpected_added={bad_added[:3]}"
        add(f"diff_audit:{rel}", stats_ok and not bad_removed and not bad_added, detail)

    # 4. Official get_relay_server function byte-identical.
    sig = "fn get_relay_server(&self, _pa: IpAddr, _pb: IpAddr) -> String {"
    pristine_srv = git_show(upstream, "HEAD:src/rendezvous_server.rs") or ""
    old_fn = extract_function(pristine_srv, sig)
    new_fn = extract_function(server_text, sig)
    add("official_get_relay_server_unchanged", old_fn is not None and old_fn == new_fn, "function body byte-identical" if old_fn == new_fn else "function body differs")

    # 5. Submodule pinned.
    sub_res = git(upstream, "submodule", "status", "libs/hbb_common")
    sub_line = sub_res.stdout.strip()
    if sub_line and entry:
        sub_sha = sub_line.split()[0].lstrip("+-")
        expected_sub = entry.get("submodules", {}).get("libs/hbb_common")
        add("submodule_pinned", sub_sha == expected_sub, f"libs/hbb_common={sub_sha}")
        dirty = len(sub_line.split()) >= 2 and sub_line.split()[1] == "dirty"
        add("submodule_clean", not dirty, "libs/hbb_common clean" if not dirty else "submodule has local modifications")
    else:
        add("submodule_pinned", True, "skipped: not a git checkout", skipped=True)

    # 6. Upstream commit matches compatibility entry.
    if entry:
        head = git(upstream, "rev-parse", "HEAD").stdout.strip()
        add("upstream_commit_matches", head == entry["commit"], f"HEAD={head}")
        add("version_in_compat_matrix", True, f"{version} status={entry.get('status')}")
    else:
        add("version_in_compat_matrix", False, f"{version} has no compatibility entry (unverified candidate)")
    return finalize(checks, version, entry, files_changed, runtime_artifacts)


def finalize(checks: list[dict], version: str, entry: dict | None, files_changed: list[str], runtime_artifacts: list[str]) -> dict:
    failed = [c for c in checks if not c["ok"]]
    skipped = [c for c in checks if c.get("skipped")]
    return {
        "ok": not failed,
        "upstream_version": version,
        "compatibility_status": entry.get("status") if entry else "unknown",
        "passed": len(checks) - len(failed) - len(skipped),
        "failed": len(failed),
        "skipped": len(skipped),
        "files_changed": files_changed,
        "runtime_artifacts": runtime_artifacts,
        "checks": checks,
        "audited_at": _dt.datetime.now(_dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }


def cmd_audit(args) -> int:
    overlay_dir = os.path.abspath(args.overlay or inj.HERE)
    upstream = os.path.abspath(args.upstream)
    report = audit(upstream, overlay_dir)
    if args.report:
        os.makedirs(os.path.dirname(os.path.abspath(args.report)), exist_ok=True)
        with open(args.report, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)
    if args.json:
        print(json.dumps(report, indent=2))
    else:
        print(f"overlay audit: upstream {report['upstream_version']} ({report['compatibility_status']}) — {'PASS' if report['ok'] else 'FAIL'}")
        for c in report["checks"]:
            mark = "SKIP" if c.get("skipped") else ("PASS" if c["ok"] else "FAIL")
            print(f"  [{mark}] {c['name']}: {c['detail']}")
    return 0 if report["ok"] else 2


def main() -> int:
    p = argparse.ArgumentParser(description="RustDesk Relay Manager overlay audit")
    p.add_argument("--overlay")
    sub = p.add_subparsers(dest="cmd", required=True)
    a = sub.add_parser("audit", help="audit an injected upstream tree")
    a.add_argument("--upstream", required=True)
    a.add_argument("--report")
    a.add_argument("--json", action="store_true")
    a.set_defaults(func=cmd_audit)
    args = p.parse_args()
    try:
        return args.func(args)
    except Exception as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
