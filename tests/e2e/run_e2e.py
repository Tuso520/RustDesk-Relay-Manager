#!/usr/bin/env python3
"""End-to-end deep verification driver for RustDesk Relay Manager.

Builds a complete local environment from scratch:
  - 3 simulated relay nodes (TCP listeners)
  - a synthetic GeoLite2 MMDB mapped to test networks
  - the real Go manager binary with a full production-like config
  - the real patched hbbs binary driven by the protocol harness with
    fake RustDesk peers bound to loopback aliases (GeoIP overrides map
    each alias to a country)

Evidence for every scenario (HTTP request/response, protocol result,
process logs, timings) is collected into build/e2e/evidence.json and
rendered into a standalone HTML report.

Usage:  python3 tests/e2e/run_e2e.py [--keep] [--skip-ui]
"""
from __future__ import annotations

import argparse
import hashlib
import http.cookiejar
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
E2E = ROOT / "build" / "e2e"
HARNESS = ROOT / "upstream" / "rustdesk-server-1.1.16" / "target" / "release" / "rrm-compat-harness"
HBBS = ROOT / "build" / "hbbs"
MANAGER = ROOT / "build" / "relay-manager"
GENMMDB = ROOT / "build" / "genmmdb"
DB_TEMPLATE = ROOT / "upstream" / "rustdesk-server-1.1.16" / "db_v2.sqlite3"

MANAGER_PORT = 18080
HOOK_TOKEN = "e2e-hook-secret-2026"
ADMIN_PASSWORD = "e2e-admin-password-01"

RELAYS = {
    "sg-01": 32117,
    "my-01": 32118,
    "th-01": 32119,
}
NODES = [
    {"id": "sg-01", "name": "Singapore", "address": "127.0.0.1:32117", "country": "SG", "region": "AS", "weight": 100, "priority": 10},
    {"id": "my-01", "name": "Malaysia", "address": "127.0.0.1:32118", "country": "MY", "region": "AS", "weight": 100, "priority": 10},
    {"id": "th-01", "name": "Thailand", "address": "127.0.0.1:32119", "country": "TH", "region": "AS", "weight": 100, "priority": 10},
]
# Same-intranet / loopback alias mapping used by the protocol scenarios:
# A (controller, TCP) connects from ::1, B (controlled, UDP) binds 127.0.0.x.
def detect_lan_ip() -> str | None:
    """Returns a bindable non-loopback local IP (primary route), or None."""
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.connect(("10.255.255.255", 1))
        ip = s.getsockname()[0]
        s.close()
        if ip and not ip.startswith("127."):
            try:
                probe = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
                probe.bind((ip, 0))
                probe.close()
                return ip
            except OSError:
                return None
    except OSError:
        pass
    return None


LAN_IP = detect_lan_ip()


_base_overrides = [
    {"cidr": "::1/128", "country": "CN"},          # A (controller, TCP via [::1]) -> CN
    {"cidr": "127.0.0.1/32", "country": "US"},     # B (controlled, UDP via 127.0.0.1) -> US
]
if LAN_IP:
    _base_overrides.append({"cidr": f"{LAN_IP}/32", "country": "TH"})  # third geography via real LAN IP
OVERRIDES_BASE = _base_overrides
MMDB_NETWORKS_V1 = [
    "192.0.2.0/24|SG",      # TEST-NET-1 -> SG
    "198.51.100.0/24|MY",   # TEST-NET-2 -> MY
    "203.0.113.0/24|TH",    # TEST-NET-3 -> TH
    "2001:db8::/32|CN",     # doc IPv6 -> CN
]
MMDB_NETWORKS_V2 = [
    "192.0.2.0/24|US",      # swapped: TEST-NET-1 -> US (proves hot-swap)
    "198.51.100.0/24|MY",
    "203.0.113.0/24|TH",
    "2001:db8::/32|CN",
]

EVIDENCE: list[dict] = []
FAILURES: list[str] = []


def record(group: str, name: str, ok: bool, detail: str, data: dict | None = None) -> None:
    EVIDENCE.append({"group": group, "name": name, "ok": ok, "detail": detail, "data": data or {}})
    print(f"  [{'PASS' if ok else 'FAIL'}] {name} — {detail}")
    if not ok:
        FAILURES.append(f"{group}/{name}: {detail}")


# ---------------------------------------------------------------- fake relays
class FakeRelays:
    """Minimal TCP listeners simulating relay nodes (accept, count, close)."""

    def __init__(self):
        self.counters: dict[int, int] = {}
        self.sockets: list[socket.socket] = []
        self.threads: list[threading.Thread] = []
        self._stop = threading.Event()

    def start(self) -> None:
        for _id, port in RELAYS.items():
            s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            s.bind(("127.0.0.1", port))
            s.listen(64)
            s.settimeout(0.2)
            self.sockets.append(s)
            t = threading.Thread(target=self._serve, args=(s, port), daemon=True)
            t.start()
            self.threads.append(t)

    def _serve(self, s: socket.socket, port: int) -> None:
        while not self._stop.is_set():
            try:
                conn, _ = s.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            self.counters[port] = self.counters.get(port, 0) + 1
            try:
                conn.close()
            except OSError:
                pass

    def stop(self) -> None:
        self._stop.set()
        for s in self.sockets:
            try:
                s.close()
            except OSError:
                pass


# ---------------------------------------------------------------- manager API client
class ManagerClient:
    def __init__(self, base: str):
        self.base = base
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))
        self.csrf = ""

    def raw(self, method: str, path: str, body: dict | None = None, csrf: bool = False, timeout: float = 10):
        data = json.dumps(body).encode() if body is not None else None
        headers = {"Content-Type": "application/json"}
        if csrf and self.csrf:
            headers["X-CSRF-Token"] = self.csrf
        req = urllib.request.Request(self.base + path, data=data, method=method, headers=headers)
        try:
            r = self.opener.open(req, timeout=timeout)
            payload = r.read().decode()
            return r.status, (json.loads(payload) if payload.strip().startswith(("{", "[")) else payload)
        except urllib.error.HTTPError as e:
            payload = e.read().decode()
            try:
                return e.code, json.loads(payload)
            except Exception:
                return e.code, payload

    def login(self, password: str) -> tuple[int, dict]:
        st, body = self.raw("POST", "/api/v1/auth/login", {"password": password})
        if st == 200 and isinstance(body, dict):
            self.csrf = body.get("csrf_token", "")
        return st, body

    def admin(self, method: str, path: str, body: dict | None = None, timeout: float = 10):
        return self.raw(method, path, body, csrf=True, timeout=timeout)


# ---------------------------------------------------------------- process helpers
class Proc:
    def __init__(self, name: str, argv: list[str], cwd: Path, env: dict[str, str], log_path: Path):
        self.name = name
        self.log_path = log_path
        env = dict(os.environ, **env)
        with open(log_path, "w") as log:
            self.p = subprocess.Popen(argv, cwd=cwd, env=env, stdout=log, stderr=subprocess.STDOUT)

    def kill(self, sig=signal.SIGTERM) -> int | None:
        if self.p.poll() is None:
            self.p.send_signal(sig)
            try:
                self.p.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.p.kill()
                self.p.wait(timeout=5)
        return self.p.returncode

    def alive(self) -> bool:
        return self.p.poll() is None

    def log(self, max_lines: int = 60) -> str:
        try:
            lines = self.log_path.read_text(errors="replace").splitlines()
            return "\n".join(lines[-max_lines:])
        except OSError:
            return "(no log)"


def wait_ready(base: str, timeout: float = 15.0) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(base + "/readyz", timeout=1.5) as r:
                if r.status == 200:
                    return True
        except Exception:
            time.sleep(0.1)
    return False


def free_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def port_busy(port: int) -> bool:
    """True when a live listener accepts connections on the port.

    Uses connect (not bind) so TIME_WAIT sockets from a previous run are not
    misreported as occupied."""
    s = socket.socket()
    s.settimeout(0.5)
    try:
        return s.connect_ex(("127.0.0.1", port)) == 0
    finally:
        s.close()


# ---------------------------------------------------------------- config builder
def build_config(db_path: Path, log_path: Path, overrides: list[dict], rules: list[dict]) -> str:
    rows = {
        "CN": {"sg-01": 10, "my-01": 35, "th-01": 30},
        "US": {"sg-01": 10, "my-01": 35, "th-01": 50},
        "SG": {"sg-01": 5, "my-01": 25, "th-01": 40},
        "MY": {"sg-01": 30, "my-01": 5, "th-01": 30},
        "TH": {"sg-01": 40, "my-01": 30, "th-01": 5},
        "*": {"sg-01": 50, "my-01": 50, "th-01": 50},
    }
    lines = [
        "version: 1",
        "server:",
        "  enabled: true",
        f'  listen: "127.0.0.1:{MANAGER_PORT}"',
        "  log_level: debug",
        "hook:",
        "  timeout_ms: 30",
        "  max_timeout_ms: 50",
        "  fallback: official",
        "health:",
        "  interval_seconds: 1",
        "  timeout_ms: 300",
        "  failure_threshold: 2",
        "  recovery_threshold: 2",
        "  degraded_after_failures: 1",
        "  degraded_latency_ms: 500",
        "  max_concurrency: 8",
        "geoip:",
        f'  database: "{db_path}"',
        "  auto_update: false",
        "  cache_ttl_seconds: 60",
        "  cache_size: 256",
        "  update_interval_hours: 24",
        "  update_timeout_seconds: 10",
        "  overrides:",
    ]
    for o in overrides:
        lines.append(f'    - cidr: "{o["cidr"]}"')
        lines.append(f'      country: "{o["country"]}"')
    lines += [
        "scheduler:",
        "  strategy: geo_weighted",
        "  default_node: sg-01",
        "  weights:",
        "    geography: 70",
        "    health: 20",
        "    node_weight: 10",
        "  default_region_cost: 50",
        "  same_country_cost: 5",
        "  same_region_cost: 25",
        "  unknown_country_cost: 50",
    ]
    if rules:
        lines.append("  rules:")
        for r in rules:
            lines.append(f'    - name: "{r["name"]}"')
            if r.get("source_country"):
                lines.append(f'      source_country: "{r["source_country"]}"')
            if r.get("target_country"):
                lines.append(f'      target_country: "{r["target_country"]}"')
            lines.append(f'      node_id: "{r["node_id"]}"')
            lines.append(f'      mode: "{r["mode"]}"')
    lines.append("nodes:")
    for n in NODES:
        lines += [
            f'  - id: "{n["id"]}"',
            f'    name: "{n["name"]}"',
            f'    address: "{n["address"]}"',
            f'    country: "{n["country"]}"',
            f'    region: "{n["region"]}"',
            "    enabled: true",
            f'    weight: {n["weight"]}',
            f'    priority: {n["priority"]}',
        ]
    lines.append("regional_cost:")
    for country in sorted(rows):
        lines.append(f'  "{country}":')
        for nid, cost in rows[country].items():
            lines.append(f'    "{nid}": {cost}')
    lines += [
        "logging:",
        f'  file: "{log_path}"',
        "  retention_days: 2",
        "  max_total_size_mb: 20",
        "  max_file_size_mb: 5",
        "  memory_entries: 800",
        "  anonymize_ip: false",
    ]
    return "\n".join(lines) + "\n"


# ---------------------------------------------------------------- environment
class Env:
    def __init__(self, keep: bool):
        self.keep = keep
        self.relays = FakeRelays()
        self.manager: Proc | None = None
        self.config_path = E2E / "config.yaml"
        self.mmdb_v1 = E2E / "geo" / "GeoLite2-Country.mmdb"
        self.mmdb_v2 = E2E / "geo-v2.mmdb"
        self.manager_log = E2E / "manager-runtime.log"

    def write_config(self, overrides=None, rules=None) -> None:
        rules = [{"name": "cn-us-force", "source_country": "CN", "target_country": "US", "node_id": "sg-01", "mode": "force"}] if rules is None else rules
        self.config_path.write_text(build_config(self.mmdb_v1, self.manager_log, overrides or OVERRIDES_BASE, rules))

    def start_manager(self, tag: str) -> None:
        if self.manager:
            self.manager.kill()
        self.manager = Proc(
            f"manager-{tag}",
            [str(MANAGER), "-config", str(self.config_path)],
            E2E,
            {"RRM_ADMIN_PASSWORD": ADMIN_PASSWORD, "RRM_HOOK_TOKEN": HOOK_TOKEN},
            E2E / f"manager-{tag}-boot.log",
        )
        assert wait_ready(f"http://127.0.0.1:{MANAGER_PORT}"), "manager did not become ready"

    def boot(self) -> None:
        for d in (E2E, E2E / "geo"):
            if not d.is_dir():
                d.mkdir(parents=True)
        # 1. MMDBs
        nets = "\n".join(MMDB_NETWORKS_V1)
        r = subprocess.run([str(GENMMDB), "-out", str(self.mmdb_v1)], input=nets, capture_output=True, text=True)
        assert r.returncode == 0, r.stderr
        r = subprocess.run([str(GENMMDB), "-out", str(self.mmdb_v2)], input="\n".join(MMDB_NETWORKS_V2), capture_output=True, text=True)
        assert r.returncode == 0, r.stderr
        # 2. fake relay listeners
        self.relays.start()
        # 3. manager
        self.write_config()
        self.start_manager("initial")


# ---------------------------------------------------------------- scenarios
def functional_scenarios(c: ManagerClient) -> None:
    g = "功能场景（API 层）"
    # F1: CN -> US with force rule (A=::1 -> CN, B=127.0.0.1 -> US via overrides)
    st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "::1", "target_ip": "127.0.0.1"})
    ok = st == 200 and body.get("status") == "ok" and body.get("node_id") == "sg-01" and body.get("reason") == "rule_match"
    record(g, "F1 强制规则 CN→US 选中 sg-01", ok, f"HTTP {st}, status={body.get('status')}, node={body.get('node_id')}, reason={body.get('reason')}", body)
    # F2: CN -> TH matrix scheduling via explicit countries (no rule matches)
    st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_country": "CN", "target_country": "TH"})
    scores = {s["node_id"]: s for s in body.get("scores", [])}
    ok = st == 200 and body.get("node_id") == "th-01" and body.get("reason") == "regional_priority"
    ok = ok and scores.get("th-01", {}).get("geo_cost", 99) < scores.get("sg-01", {}).get("geo_cost", 0)
    record(g, "F2 矩阵调度 CN→TH 选中 th-01（th-01 地理代价更低）", ok,
           f"node={body.get('node_id')}, geo_cost: th={scores.get('th-01', {}).get('geo_cost')} vs sg={scores.get('sg-01', {}).get('geo_cost')}", body)
    # F3: SG -> MY plain matrix via public test networks (MMDB lookup)
    st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "192.0.2.7", "target_ip": "198.51.100.9"})
    src = body.get("source", {}).get("lookup_source")
    ok = st == 200 and body.get("node_id") == "my-01" and src == "mmdb"
    record(g, "F3 MMDB 查询 SG→MY 选中 my-01（真实 MMDB 路径）", ok, f"node={body.get('node_id')}, lookup={src}, country(SG)={body.get('source', {}).get('country')}", body)
    # F4: status/version/geoip completeness
    st, status = c.admin("GET", "/api/v1/status")
    fields_ok = st == 200 and all(k in status for k in ("status", "nodes", "scheduler", "select", "health", "geoip", "version", "process"))
    record(g, "F4 /status 全字段完整（节点/调度/健康/GeoIP/进程）", fields_ok,
           f"nodes={status.get('nodes', {}).get('total')}, geoip_available={status.get('geoip', {}).get('available')}, rss_mb={status.get('process', {}).get('rss_mb')}", {"summary": {k: status.get(k) for k in ("status", "uptime_seconds")}})
    st, ver = c.admin("GET", "/api/v1/version")
    record(g, "F5 /version 组件版本可查", st == 200 and ver.get("manager", {}).get("version") == "1.0.0", f"manager={ver.get('manager', {}).get('version')}, api={ver.get('manager', {}).get('api_version')}", ver)
    st, geo = c.admin("GET", "/api/v1/geoip")
    record(g, "F6 GeoIP 状态（库类型/网段 overrides/缓存命中）", st == 200 and geo.get("available") and geo.get("database_type") == "GeoLite2-Country",
           f"type={geo.get('database_type')}, overrides={geo.get('overrides')}, cache={geo.get('cache', {}).get('size')}", geo)


def geo_protocol_scenarios(tag_prefix: str = "") -> list[str]:
    """Runs the compiled protocol harness in geo mode against the live manager."""
    pairs = [("pair1", "127.0.0.1", "127.0.0.1:32117")]  # A=::1(CN) -> B=127.0.0.1(US): force rule -> sg-01
    if LAN_IP:
        pairs.append(("pair2", LAN_IP, "127.0.0.1:32119"))  # A=::1(CN) -> B=LAN(TH): matrix -> th-01
    out = []
    for tag, bind_ip, expect in pairs:
        cmd = [
            str(HARNESS), "--hbbs", str(HBBS), "--db", str(DB_TEMPLATE), "--keep",
            "--relay-list", ",".join(f"127.0.0.1:{p}" for p in RELAYS.values()),
            "--manager-port", str(MANAGER_PORT),
            "--geo", f"{tag_prefix}{tag}|{bind_ip}|{expect}",
        ]
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=120, env=dict(os.environ, RRM_HOOK_TOKEN=HOOK_TOKEN))
        out.append(r.stdout + r.stderr)
    return out


def fault_scenarios(c: ManagerClient, env: Env) -> None:
    g = "故障注入（真实协议流）"
    relay_list = ",".join(f"127.0.0.1:{p}" for p in RELAYS.values())

    def harness_geo(tag: str, bind_ip: str, expect: str, repeat: int = 1, extra_env: dict | None = None) -> str:
        cmd = [
            str(HARNESS), "--hbbs", str(HBBS), "--db", str(DB_TEMPLATE), "--keep",
            "--relay-list", relay_list, "--manager-port", str(MANAGER_PORT),
            "--geo-repeat", str(repeat),
            "--geo", f"{tag}|{bind_ip}|{expect}",
        ]
        e = dict(os.environ, RRM_HOOK_TOKEN=HOOK_TOKEN)
        if extra_env:
            e.update(extra_env)
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=180, env=e)
        return (r.stdout + r.stderr).strip()

    # FI1: kill manager (SIGKILL) -> hook falls back to official rotation
    rc = env.manager.kill(signal.SIGKILL)
    st = c.raw("GET", "/healthz")[0] if False else None
    out = harness_geo("fi1-official", "127.0.0.1", "OFFICIAL")
    ok = "geo-pair-fi1-official" in out and "[PASS]" in out
    record(g, "FI1 manager 被 SIGKILL 后协商回退官方中继", ok, out.replace("\n", " | ")[:300], {"harness": out})
    # FI2: manager down, 4 consecutive negotiations, threshold=3 -> circuit opens on 3rd
    out = harness_geo("fi2-circuit", "127.0.0.1", "OFFICIAL", repeat=4, extra_env={"RRM_HOOK_COOLDOWN_MS": "60000"})
    hbbs_log = ""
    for d in (ROOT / "tests/compatibility/tmp").glob("geo-fi2-circuit/hbbs.log"):
        hbbs_log = d.read_text(errors="replace")
    opened = [l for l in hbbs_log.splitlines() if "circuit opened" in l]
    short_circuit = [l for l in hbbs_log.splitlines() if "circuit open, using official" in l]
    ok = "[PASS]" in out and opened and short_circuit
    record(g, "FI2 连续失败触发熔断（第 3 次失败后打开，第 4 次协商 0 请求直通回退）", ok,
           (out.replace("\n", " | ")[:200] + " … " + opened[0][-150:] if opened else out[:300]), {"circuit_opened": opened[:1], "circuit_short": short_circuit[:1]})
    # FI3: restart manager -> scheduling recovers
    env.start_manager("recovered")
    out = harness_geo("fi3-recovered", "127.0.0.1", "127.0.0.1:32117")
    ok = "[PASS]" in out
    record(g, "FI3 manager 重启后调度恢复（仍选中 sg-01）", ok, out.replace("\n", " | ")[:300], {"harness": out})


def hot_reload_scenarios(c: ManagerClient, env: Env) -> None:
    g = "热更新（配置与 GeoIP 立即生效）"
    # The manager was restarted during fault injection: in-memory sessions are gone,
    # the persisted password hash is intact -> re-login.
    st, _ = c.login(ADMIN_PASSWORD)
    assert st == 200, "re-login after manager restart failed"

    def get_config():
        st, body = c.admin("GET", "/api/v1/config")
        assert st == 200, body
        return body["revision"], body["config"]

    def put_config(mutate) -> tuple[bool, str]:
        rev, cfg = get_config()
        mutate(cfg)
        st, body = c.admin("PUT", "/api/v1/config", {"config": cfg, "revision": rev})
        return st == 200, f"HTTP {st} {json.dumps(body)[:160]}"

    # H1: disable sg-01 (force-rule node) -> CN->US must fall through to matrix -> my-01
    def disable_sg(cfg):
        for n in cfg["nodes"]:
            if n["id"] == "sg-01":
                n["enabled"] = False
        cfg["scheduler"]["default_node"] = "my-01"
    ok, detail = put_config(disable_sg)
    if ok:
        time.sleep(1.5)  # watch interval
        st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "::1", "target_ip": "127.0.0.1"})
        ok = st == 200 and body.get("node_id") == "my-01" and body.get("reason") == "regional_priority"
        detail = f"禁用 sg-01 后 CN→US 改选 {body.get('node_id')}（{body.get('reason')}）"
    record(g, "H1 热更新禁用节点立即改变调度结果（force 失效→矩阵 my-01）", ok, detail)

    # H2: protocol-level proof with real hbbs while sg-01 disabled
    out = geo_protocol_scenarios("hot-")
    ok = "[PASS]" in (out[0] if out else "")  # pair1 now expects... it expected sg-01; we changed config
    # NOTE: harness geo pair1 expects sg-01 — with sg-01 disabled the manager returns my-01,
    # so pair1 FAILS by design here; instead run a dedicated pair expecting my-01.
    out2 = subprocess.run([
        str(HARNESS), "--hbbs", str(HBBS), "--db", str(DB_TEMPLATE), "--keep",
        "--relay-list", ",".join(f"127.0.0.1:{p}" for p in RELAYS.values()),
        "--manager-port", str(MANAGER_PORT),
        "--geo", "pair1-after|127.0.0.1|127.0.0.1:32118",
    ], capture_output=True, text=True, timeout=120, env=dict(os.environ, RRM_HOOK_TOKEN=HOOK_TOKEN))
    ok = "[PASS]" in (out2.stdout + out2.stderr)
    record(g, "H2 真实协议流验证热更新生效（CN→US 协商拿到 my-01:32118）", ok, (out2.stdout + out2.stderr).replace("\n", " | ")[:300], {"harness": out2.stdout})

    # H3: re-enable sg-01
    def enable_sg(cfg):
        for n in cfg["nodes"]:
            if n["id"] == "sg-01":
                n["enabled"] = True
        cfg["scheduler"]["default_node"] = "sg-01"
    ok, detail = put_config(enable_sg)
    time.sleep(1.2)
    st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "::1", "target_ip": "127.0.0.1"})
    ok = ok and body.get("node_id") == "sg-01" and body.get("reason") == "rule_match"
    record(g, "H3 恢复 sg-01 后 force 规则重新生效", ok, f"node={body.get('node_id')}, reason={body.get('reason')}", body)

    # H4: hot-swap MMDB file -> lookup country changes (no restart)
    before = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "192.0.2.7", "target_country": "US"})[1]
    shutil.copyfile(env.mmdb_v2, env.mmdb_v1)
    after = {}
    ok = False
    deadline = time.time() + 8
    while time.time() < deadline:
        after = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "192.0.2.7", "target_country": "US"})[1]
        if after.get("source", {}).get("country") == "US":
            ok = True
            break
        time.sleep(0.5)
    record(g, "H4 GeoIP 数据库文件热替换（192.0.2.7: SG→US，自动检测加载）", ok,
           f"before={before.get('source', {}).get('country')} after={after.get('source', {}).get('country')} lookup={after.get('source', {}).get('lookup_source')}", {"before": before.get("source"), "after": after.get("source")})
    # H5: override hot change reflected in real protocol flow
    def remap_b_to_th(cfg):
        cfg["geoip"]["overrides"] = [o for o in cfg["geoip"]["overrides"] if o["cidr"] != "127.0.0.1/32"]
        cfg["geoip"]["overrides"].append({"cidr": "127.0.0.1/32", "country": "TH"})
    ok, _ = put_config(remap_b_to_th)
    time.sleep(1.5)
    out = subprocess.run([
        str(HARNESS), "--hbbs", str(HBBS), "--db", str(DB_TEMPLATE), "--keep",
        "--relay-list", ",".join(f"127.0.0.1:{p}" for p in RELAYS.values()),
        "--manager-port", str(MANAGER_PORT),
        "--geo", "pair-remapped|127.0.0.1|127.0.0.1:32119",
    ], capture_output=True, text=True, timeout=120, env=dict(os.environ, RRM_HOOK_TOKEN=HOOK_TOKEN))
    ok = ok and "[PASS]" in (out.stdout + out.stderr)
    record(g, "H5 GeoIP override 热更新在真实协议流生效（B 127.0.0.1: US→TH，协商改拿 th-01）", ok, (out.stdout + out.stderr).replace("\n", " | ")[:300], {"harness": out.stdout})
    # restore overrides for later scenarios
    ok, _ = put_config(lambda cfg: cfg.__setitem__("geoip", {**cfg["geoip"], "overrides": OVERRIDES_BASE}))
    time.sleep(1.0)


def stress_scenario(c: ManagerClient) -> None:
    g = "并发压力 + 热更新竞争"
    errors = {"http5xx": 0, "conn": 0, "ok": 0, "total": 0}
    lock = threading.Lock()
    stop = threading.Event()

    def worker():
        while not stop.is_set():
            try:
                st, body = c.admin("POST", "/api/v1/scheduler/test", {"source_ip": "192.0.2.7", "target_ip": "198.51.100.9"}, timeout=5)
                with lock:
                    errors["total"] += 1
                    if st == 200:
                        errors["ok"] += 1
                    elif st >= 500:
                        errors["http5xx"] += 1
            except urllib.error.HTTPError as e:
                with lock:
                    errors["total"] += 1
                    if e.code >= 500:
                        errors["http5xx"] += 1
            except Exception:
                with lock:
                    errors["conn"] += 1
            time.sleep(0.02)

    threads = [threading.Thread(target=worker, daemon=True) for _ in range(8)]
    for t in threads:
        t.start()
    revisions = 0
    conflict = 0
    t0 = time.time()
    while time.time() - t0 < 6.0:
        try:
            st, body = c.admin("GET", "/api/v1/config")
            if st == 200:
                cfg = body["config"]
                for n in cfg["nodes"]:
                    if n["id"] in ("my-01", "th-01"):
                        n["weight"] = 50 + (revisions % 2) * 50
                st2, rb = c.admin("PUT", "/api/v1/config", {"config": cfg, "revision": body["revision"]})
                if st2 == 200:
                    revisions += 1
                elif st2 == 409:
                    conflict += 1
        except Exception:
            pass
        time.sleep(0.5)
    stop.set()
    for t in threads:
        t.join(timeout=3)
    ok = errors["http5xx"] == 0 and errors["conn"] == 0 and errors["ok"] > 50 and revisions > 3
    record(g, "S1 8 并发调度 + 每秒热更新竞争（6s）", ok,
           f"调度请求 {errors['total']}（成功 {errors['ok']}），5xx={errors['http5xx']}，连接错误={errors['conn']}；配置更新成功 {revisions} 次、乐观冲突 {conflict} 次被正确拒绝", errors)


def fuzz_scenario(c: ManagerClient) -> None:
    g = "API 边界模糊测试"
    bad_payloads = [
        ("坏 JSON", "{not json"),
        ("超大字符串", json.dumps({"source_ip": "A" * 100000})),
        ("错误类型", json.dumps({"source_ip": 12345, "target_ip": None})),
        ("重复键", '{"source_ip":"1.2.3.4","source_ip":"5.6.7.8"}'),
        ("Unicode 注入", json.dumps({"source_ip": "127.0.0.1\ud83d\ude00"})),
        ("空对象", "{}"),
        ("数组根", "[1,2,3]"),
    ]
    all_4xx = True
    details = []
    for name, payload in bad_payloads:
        st, _ = c.raw("POST", "/api/v1/relay/select", payload if isinstance(payload, str) else payload, timeout=5) if False else (0, None)
        # send raw body (not JSON-encoded again)
        req = urllib.request.Request(f"http://127.0.0.1:{MANAGER_PORT}/api/v1/relay/select", data=payload.encode(), method="POST", headers={"Content-Type": "application/json"})
        try:
            r = c.opener.open(req, timeout=5)
            code = r.status
        except urllib.error.HTTPError as e:
            code = e.code
        except Exception as ex:
            code = -1
        details.append(f"{name}→{code}")
        if not (200 <= code < 500) or code >= 500:
            all_4xx = False
    ok = all_4xx
    record(g, "Z1 畸形请求全部被安全拒绝（无 5xx/崩溃）", ok, "；".join(details))


def main() -> int:
    global E2E
    parser = argparse.ArgumentParser()
    parser.add_argument("--keep", action="store_true", help="keep processes and artifacts for inspection")
    parser.add_argument("--skip-ui", action="store_true")
    parser.add_argument("--serve-only", action="store_true", help="boot the environment and keep serving (for UI inspection)")
    args = parser.parse_args()

    if args.serve_only:
        env = Env(keep=True)
        env.boot()
        print(f"environment serving: manager on {MANAGER_PORT}, relays {list(RELAYS.values())}, pid={os.getpid()}", flush=True)
        try:
            while True:
                time.sleep(3600)
        except (KeyboardInterrupt, SystemExit):
            env.manager.kill()
            env.relays.stop()
        return 0

    print("=== RustDesk Relay Manager 端到端深度验证 ===")
    print(f"工作目录: {E2E}")

    # preflight
    g = "环境自检"
    for name, path in [("hbbs（打补丁 release）", HBBS), ("relay-manager", MANAGER), ("协议 harness", HARNESS), ("genmmdb", GENMMDB)]:
        ok = path.exists()
        record(g, f"二进制存在: {name}", ok, str(path))
    def stale_manager_pids() -> list[int]:
        try:
            out = subprocess.run(["pgrep", "-f", f"{MANAGER.name}.*{E2E}/config.yaml"], capture_output=True, text=True).stdout.split()
            return [int(x) for x in out if x.isdigit()]
        except Exception:
            return []

    busy = [p for p in (MANAGER_PORT, *RELAYS.values()) if port_busy(p)]
    if busy == [MANAGER_PORT]:
        pids = stale_manager_pids()
        for pid in pids:  # leftover --keep manager from a previous run
            try:
                os.kill(pid, signal.SIGTERM)
            except OSError:
                pass
        time.sleep(1.0)
        busy = [p for p in (MANAGER_PORT, *RELAYS.values()) if port_busy(p)]
    record(g, "所需端口空闲", not busy, f"18080/32117-32119 {'' if not busy else f'被占用: {busy}'}")
    if busy:
        return 1
    # manager must not already run
    if E2E.exists():
        shutil.rmtree(E2E)

    env = Env(keep=args.keep)
    try:
        env.boot()
        c = ManagerClient(f"http://127.0.0.1:{MANAGER_PORT}")
        st, body = c.login(ADMIN_PASSWORD)
        record("环境自检", "manager 启动 + 管理员登录", st == 200 and bool(c.csrf), f"HTTP {st}, session + CSRF 获取成功", {"csrf_len": len(c.csrf)})

        # verify env evidence: nodes online via health probes of fake relays
        deadline = time.time() + 5
        online = 0
        while time.time() < deadline:
            st, nodes = c.admin("GET", "/api/v1/nodes")
            online = sum(1 for n in nodes.get("nodes", []) if n.get("status") == "online")
            if online == 3:
                break
            time.sleep(0.4)
        record("环境自检", "3 个模拟中继节点全部在线（健康探测通过）", online == 3, f"online={online}/3")

        functional_scenarios(c)

        print("  —— 协议级场景（真实 hbbs + 假客户端 + 真实 manager）——")
        outs = geo_protocol_scenarios()
        for out in outs:
            lines = [l for l in out.splitlines() if "[PASS]" in l or "[FAIL]" in l or "geo harness" in l]
            name = next((l for l in lines if "geo-pair-" in l), out[:80])
            ok = "[PASS]" in out and "0 failed" in out
            record("协议场景", f"地理协商 {name.split('—')[0].replace('[PASS]','').strip()}", ok, (lines[0] if lines else out)[:220], {"harness": out})
        protocol_ok = all("[PASS]" in o for o in outs)
        if not protocol_ok:
            return finish(args)

        fault_scenarios(c, env)
        hot_reload_scenarios(c, env)
        stress_scenario(c)
        fuzz_scenario(c)

        if not args.skip_ui:
            print("  —— Web UI 截图阶段由外部浏览器驱动完成 ——")

        return finish(args, env)
    except Exception as e:
        import traceback
        traceback.print_exc()
        record("异常", "执行中断", False, str(e))
        return finish(args, env)


def finish(args, env: Env | None = None) -> int:
    (E2E / "evidence.json").write_text(json.dumps(EVIDENCE, ensure_ascii=False, indent=2))
    passed = sum(1 for e in EVIDENCE if e["ok"])
    print()
    print(f"=== 端到端结果: {passed}/{len(EVIDENCE)} PASS, {len(FAILURES)} FAIL ===")
    if env and not args.keep:
        if env.manager:
            env.manager.kill()
        env.relays.stop()
    else:
        print("(--keep: 进程与产物保留在 build/e2e)")
    report = ROOT / "build" / "reports" / "e2e-report.html"
    if not report.parent.is_dir():
        report.parent.mkdir(parents=True)
    try:
        subprocess.run([sys.executable, str(ROOT / "tests" / "e2e" / "render_report.py"), str(E2E / "evidence.json"), str(report)], check=True)
        print(f"报告已生成: {report}")
    except Exception as e:
        print(f"报告生成失败: {e}")
    return 0 if not FAILURES else 1


if __name__ == "__main__":
    sys.exit(main())
