#!/usr/bin/env python3
"""Check the official rustdesk/rustdesk-server repository for new stable releases and
compare them with the project's compatibility matrix (overlay/compatibility.json).

Exit codes:
  0  latest official stable release is covered by a verified compatibility entry
  2  a newer official release exists and needs adaptation (see docs/upgrade.md)
  1  error (network, API, parse)
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
DEFAULT_REPO = "rustdesk/rustdesk-server"


def version_key(v: str):
    nums = [int(x) for x in re.findall(r"\d+", v)]
    while len(nums) < 3:
        nums.append(0)
    return tuple(nums)


def fetch_latest(repo: str, timeout: float = 15.0) -> dict:
    url = f"https://api.github.com/repos/{repo}/releases/latest"
    req = urllib.request.Request(url, headers={
        "User-Agent": "rustdesk-relay-manager-check-update/1.0",
        "Accept": "application/vnd.github+json",
    })
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def load_compat(path: str) -> dict:
    with open(path, "r", encoding="utf-8") as f:
        return json.load(f)


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--repo", default=DEFAULT_REPO, help="upstream GitHub repository")
    p.add_argument("--compat", default=os.path.join(ROOT, "overlay", "compatibility.json"))
    p.add_argument("--json", action="store_true")
    p.add_argument("--latest-version", action="store_true", help="print only the latest release tag")
    args = p.parse_args()

    try:
        compat = load_compat(args.compat)
    except Exception as exc:
        print(f"error: cannot read compatibility matrix: {exc}", file=sys.stderr)
        return 1
    try:
        rel = fetch_latest(args.repo)
    except Exception as exc:
        print(f"error: cannot query GitHub releases for {args.repo}: {exc}", file=sys.stderr)
        return 1

    latest = (rel.get("tag_name") or "").strip()
    if not latest:
        print("error: upstream release has no tag_name", file=sys.stderr)
        return 1
    if args.latest_version:
        print(latest)
        return 0

    known = {e["version"]: e for e in compat.get("upstreams", [])}
    verified = [v for v, e in known.items() if e.get("status") == "verified"]
    latest_compatible = max(verified, key=version_key) if verified else ""
    entry = known.get(latest)
    up_to_date = entry is not None and entry.get("status") == "verified"
    newer = version_key(latest) > version_key(latest_compatible) if latest_compatible else True

    result = {
        "repo": args.repo,
        "latest_upstream": latest,
        "published_at": rel.get("published_at"),
        "release_url": rel.get("html_url"),
        "latest_compatible": latest_compatible,
        "latest_status": entry.get("status") if entry else "unknown",
        "up_to_date": up_to_date,
        "needs_adaptation": (not up_to_date) and newer,
        "hook_version": compat.get("hook_version"),
        "known_versions": sorted(known.keys(), key=version_key),
    }
    if args.json:
        print(json.dumps(result, indent=2))
    else:
        print(f"upstream repo          : {args.repo}")
        print(f"latest stable release  : {latest} (published {rel.get('published_at', '?')})")
        print(f"latest compatible      : {latest_compatible} (hook {compat.get('hook_version')})")
        if up_to_date:
            print("status                 : UP TO DATE - no adaptation needed")
        elif entry is not None:
            print(f"status                 : release {latest} has compatibility status '{entry.get('status')}' - run the adaptation workflow")
        else:
            print(f"status                 : NEW upstream release {latest} needs adaptation")
            print(f"next step              : scripts/fetch-upstream.sh --version {latest} then follow docs/upgrade.md")
    if up_to_date:
        return 0
    if newer or entry is not None:
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
