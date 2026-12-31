#!/usr/bin/env python3
"""Tests for the overlay tooling and release scripts (Python standard library unittest).

Run:  python3 -m unittest discover -s tests/compatibility -p 'test_*.py' -v

Tests that need the official source tree use the clean checkout under upstream/ (created by
scripts/fetch-upstream.sh). When it is absent those tests are skipped with a clear message.
"""
from __future__ import annotations

import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
OVERLAY = os.path.join(ROOT, "overlay")
INJECT = os.path.join(OVERLAY, "inject.py")
VERIFY = os.path.join(OVERLAY, "verify.py")


def load_script(name: str, path: str):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def upstream_dir() -> str | None:
    cur = os.path.join(ROOT, "upstream", "CURRENT")
    if os.path.isfile(cur):
        version = open(cur).read().strip()
        d = os.path.join(ROOT, "upstream", f"rustdesk-server-{version}")
        if os.path.isdir(os.path.join(d, ".git")):
            return d
    return None


def run(cmd, cwd=None, check=False):
    return subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, check=check)


def clone_clean(src: str, dst: str) -> bool:
    """Clone the shallow upstream checkout locally (fast, shares objects)."""
    r = run(["git", "clone", "--quiet", "--no-hardlinks", src, dst])
    if r.returncode != 0:
        # Fall back to copying the working tree + .git (excluding build artifacts).
        os.makedirs(dst, exist_ok=True)
        for name in os.listdir(src):
            if name in ("target",):
                continue
            s, d = os.path.join(src, name), os.path.join(dst, name)
            if os.path.isdir(s):
                shutil.copytree(s, d, symlinks=True)
            else:
                shutil.copy2(s, d)
        return os.path.isdir(os.path.join(dst, ".git"))
    return True


@unittest.skipUnless(upstream_dir(), "upstream checkout not present (run scripts/fetch-upstream.sh)")
class OverlayInjectionTests(unittest.TestCase):
    upstream: str

    @classmethod
    def setUpClass(cls):
        cls.upstream = upstream_dir()
        cls.tmp = tempfile.mkdtemp(prefix="rrm-overlay-test-")
        cls.clean = os.path.join(cls.tmp, "clean")
        assert clone_clean(cls.upstream, cls.clean), "failed to create clean clone"
        # Make sure the clone starts un-injected even if the working upstream was modified.
        run(["git", "-C", cls.clean, "checkout", "--", "src/lib.rs", "src/rendezvous_server.rs"])
        hook = os.path.join(cls.clean, "src/relay_hook.rs")
        if os.path.exists(hook):
            os.remove(hook)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def fresh_clone(self, name: str) -> str:
        dst = os.path.join(self.tmp, name)
        shutil.rmtree(dst, ignore_errors=True)
        self.assertTrue(clone_clean(self.clean, dst))
        return dst

    def test_01_patch_inject_verify_idempotent(self):
        tree = self.fresh_clone("t-patch")
        r = run([sys.executable, INJECT, "apply", "--upstream", tree, "--json"])
        self.assertEqual(r.returncode, 0, r.stderr + r.stdout)
        rep = json.loads(r.stdout)
        self.assertEqual(rep["result"], "injected")
        self.assertEqual(rep["method"], "git-patch")
        self.assertFalse(rep["candidate"])
        # Verify passes with every check green.
        v = run([sys.executable, VERIFY, "audit", "--upstream", tree, "--json"])
        self.assertEqual(v.returncode, 0, v.stdout + v.stderr)
        audit = json.loads(v.stdout)
        self.assertTrue(audit["ok"])
        self.assertEqual(audit["failed"], 0)
        names = {c["name"] for c in audit["checks"]}
        for required in ("module_decl", "hook_markers", "hook_file_matches_overlay", "forbidden_files_unchanged",
                         "whitelist_only", "diff_audit:src/lib.rs", "diff_audit:src/rendezvous_server.rs",
                         "official_get_relay_server_unchanged", "submodule_pinned"):
            self.assertIn(required, names)
        # Second apply is idempotent.
        r2 = run([sys.executable, INJECT, "apply", "--upstream", tree, "--json"])
        self.assertEqual(r2.returncode, 0, r2.stderr)
        self.assertEqual(json.loads(r2.stdout)["result"], "already_injected")

    def test_02_structural_matches_patch_byte_for_byte(self):
        a = self.fresh_clone("t-struct-a")
        b = self.fresh_clone("t-struct-b")
        self.assertEqual(run([sys.executable, INJECT, "apply", "--upstream", a]).returncode, 0)
        r = run([sys.executable, INJECT, "apply", "--upstream", b, "--no-patch", "--json"])
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(json.loads(r.stdout)["method"], "structural-anchors")
        for rel in ("src/lib.rs", "src/rendezvous_server.rs", "src/relay_hook.rs"):
            pa, pb = os.path.join(a, rel), os.path.join(b, rel)
            self.assertEqual(open(pa, "rb").read(), open(pb, "rb").read(), f"{rel} differs between methods")

    def test_03_audit_detects_forbidden_edit(self):
        tree = self.fresh_clone("t-forbidden")
        self.assertEqual(run([sys.executable, INJECT, "apply", "--upstream", tree]).returncode, 0)
        with open(os.path.join(tree, "src/hbbr.rs"), "a") as f:
            f.write("\n// tampered\n")
        v = run([sys.executable, VERIFY, "audit", "--upstream", tree, "--json"])
        self.assertEqual(v.returncode, 2)
        audit = json.loads(v.stdout)
        self.assertFalse(audit["ok"])
        failed = {c["name"] for c in audit["checks"] if not c["ok"]}
        self.assertIn("forbidden_files_unchanged", failed)
        self.assertIn("whitelist_only", failed)

    def test_04_audit_detects_official_function_change(self):
        tree = self.fresh_clone("t-official-fn")
        self.assertEqual(run([sys.executable, INJECT, "apply", "--upstream", tree]).returncode, 0)
        p = os.path.join(tree, "src/rendezvous_server.rs")
        src = open(p).read()
        needle = "fn get_relay_server(&self, _pa: IpAddr, _pb: IpAddr) -> String {"
        self.assertIn(needle, src)
        src = src.replace(needle, needle + "\n        let _tampered = true;", 1)
        open(p, "w").write(src)
        v = run([sys.executable, VERIFY, "audit", "--upstream", tree, "--json"])
        self.assertEqual(v.returncode, 2)
        failed = {c["name"] for c in json.loads(v.stdout)["checks"] if not c["ok"]}
        self.assertIn("official_get_relay_server_unchanged", failed)
        self.assertIn("diff_audit:src/rendezvous_server.rs", failed)

    def test_05_pristine_hash_mismatch_rejected(self):
        tree = self.fresh_clone("t-tampered-source")
        with open(os.path.join(tree, "src/lib.rs"), "a") as f:
            f.write("\n// sneaky change before injection\n")
        r = run([sys.executable, INJECT, "apply", "--upstream", tree])
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("pristine hash mismatch", r.stderr)
        # Injection must have been rolled back / not left partially applied.
        self.assertNotIn("relay_hook", open(os.path.join(tree, "src/lib.rs")).read())
        self.assertFalse(os.path.exists(os.path.join(tree, "src/relay_hook.rs")))

    def test_06_partial_injection_is_detected(self):
        tree = self.fresh_clone("t-partial")
        self.assertEqual(run([sys.executable, INJECT, "apply", "--upstream", tree]).returncode, 0)
        # Remove only the module declaration to simulate a broken manual edit.
        p = os.path.join(tree, "src/lib.rs")
        open(p, "w").write(open(p).read().replace("pub mod relay_hook;", ""))
        r = run([sys.executable, INJECT, "apply", "--upstream", tree])
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("partially injected", r.stderr)
        chk = run([sys.executable, INJECT, "check", "--upstream", tree, "--json"])
        self.assertEqual(chk.returncode, 2)
        self.assertTrue(json.loads(chk.stdout)["partial"])

    def test_07_unknown_version_requires_explicit_candidate_flag(self):
        tree = self.fresh_clone("t-unknown")
        cargo = os.path.join(tree, "Cargo.toml")
        txt = open(cargo).read().replace('version = "1.1.16"', 'version = "9.9.9"', 1)
        self.assertIn('version = "9.9.9"', txt)
        open(cargo, "w").write(txt)
        r = run([sys.executable, INJECT, "apply", "--upstream", tree])
        self.assertEqual(r.returncode, 3, r.stderr)
        self.assertIn("no verified compatibility entry", r.stderr)
        r2 = run([sys.executable, INJECT, "apply", "--upstream", tree, "--allow-unknown", "--json"])
        self.assertEqual(r2.returncode, 0, r2.stderr)
        self.assertTrue(json.loads(r2.stdout)["candidate"])
        # Candidate must fail the audit (not verified) and never be treated as verified.
        v = run([sys.executable, VERIFY, "audit", "--upstream", tree, "--json"])
        self.assertEqual(v.returncode, 2)
        failed = {c["name"] for c in json.loads(v.stdout)["checks"] if not c["ok"]}
        self.assertIn("version_in_compat_matrix", failed)

    def test_08_list_and_status(self):
        r = run([sys.executable, INJECT, "list"])
        self.assertEqual(r.returncode, 0)
        self.assertIn("1.1.16", r.stdout)
        tree = self.fresh_clone("t-status")
        s = run([sys.executable, INJECT, "status", "--upstream", tree, "--json"])
        self.assertEqual(s.returncode, 0)
        self.assertFalse(json.loads(s.stdout)["injected"])


class CheckUpdateLogicTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.mod = load_script("check_update", os.path.join(ROOT, "scripts", "check-update.py"))

    def run_main(self, latest_tag):
        compat = {"hook_version": "1.0.0", "upstreams": [
            {"version": "1.1.15", "status": "verified"},
            {"version": "1.1.16", "status": "verified"},
        ]}
        fake_rel = {"tag_name": latest_tag, "published_at": "2026-01-01T00:00:00Z", "html_url": "https://example.invalid"}
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            json.dump(compat, f)
            path = f.name
        try:
            argv = ["check-update.py", "--compat", path, "--json"]
            with mock.patch.object(sys, "argv", argv), mock.patch.object(self.mod, "fetch_latest", return_value=fake_rel):
                from io import StringIO
                from contextlib import redirect_stdout
                buf = StringIO()
                with redirect_stdout(buf):
                    code = self.mod.main()
                return code, json.loads(buf.getvalue())
        finally:
            os.unlink(path)

    def test_known_latest_is_up_to_date(self):
        code, out = self.run_main("1.1.16")
        self.assertEqual(code, 0)
        self.assertTrue(out["up_to_date"])
        self.assertFalse(out["needs_adaptation"])
        self.assertEqual(out["latest_compatible"], "1.1.16")

    def test_newer_release_needs_adaptation(self):
        code, out = self.run_main("1.1.17")
        self.assertEqual(code, 2)
        self.assertFalse(out["up_to_date"])
        self.assertTrue(out["needs_adaptation"])

    def test_version_key_numeric_order(self):
        k = self.mod.version_key
        self.assertGreater(k("1.1.16"), k("1.1.9"))
        self.assertEqual(k("1.1"), k("1.1.0"))


class ScriptSyntaxTests(unittest.TestCase):
    def test_shell_scripts_parse(self):
        scripts = []
        for base in ("scripts", "."):
            d = os.path.join(ROOT, base)
            for name in sorted(os.listdir(d)):
                if name.endswith(".sh"):
                    scripts.append(os.path.join(d, name))
        self.assertGreaterEqual(len(scripts), 6)
        for path in scripts:
            r = run(["bash", "-n", path])
            self.assertEqual(r.returncode, 0, f"{path}: {r.stderr}")

    def test_python_scripts_compile(self):
        import py_compile
        paths = [os.path.join(OVERLAY, "inject.py"), os.path.join(OVERLAY, "verify.py"),
                 os.path.join(ROOT, "scripts", "check-update.py")]
        for path in paths:
            py_compile.compile(path, doraise=True)


if __name__ == "__main__":
    unittest.main(verbosity=2)
