//! Protocol-level compatibility harness for RustDesk Relay Manager.
//!
//! Spawns the real patched hbbs binary and drives the official rendezvous handshake with
//! fake RustDesk peers (protobuf messages from hbb_common, same code the official client uses):
//!
//!   Peer B (controlled): UDP RegisterPeer, then waits for PunchHole / FetchLocalAddr and
//!                        answers with PunchHoleSent / LocalAddr over TCP.
//!   Peer A (controller): TCP PunchHoleRequest{id: B} and receives PunchHoleResponse.
//!
//! The relay address delivered to B and A must be identical in every scenario. Manager
//! responses are provided by an in-process mock HTTP server with configurable behavior,
//! and in the final scenario by the real Go relay-manager binary.
//!
//! Usage: rrm-compat-harness --hbbs <patched hbbs> --db <db_v2.sqlite3> [--manager <relay-manager>] [--keep]

use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use hbb_common::protobuf::Message as _;
use hbb_common::rendezvous_proto::*;
use hbb_common::tcp::FramedStream;
use hbb_common::tokio;
use hbb_common::tokio::io::{AsyncReadExt, AsyncWriteExt};
use hbb_common::tokio::net::{TcpListener, TcpStream, UdpSocket};
use serde_json::{json, Value};

const RELAY_A: &str = "127.0.0.1:31117";
const RELAY_B: &str = "127.0.0.1:31118";
const RELAY_LIST: &str = "127.0.0.1:31117,127.0.0.1:31118";

// ---------------------------------------------------------------------------------------
// Mock manager HTTP server
// ---------------------------------------------------------------------------------------

#[derive(Clone)]
enum Behavior {
    Ok(String),
    Fallback,
    InvalidJson,
    Status500,
    Slow(u64, String),
}

struct MockState {
    behavior: Behavior,
    requests: Vec<Value>,
    tokens: Vec<String>,
}

type Shared = Arc<Mutex<MockState>>;

fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    haystack.windows(needle.len()).position(|w| w == needle)
}

async fn start_mock(behavior: Behavior) -> (SocketAddr, Shared) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let shared: Shared = Arc::new(Mutex::new(MockState { behavior, requests: Vec::new(), tokens: Vec::new() }));
    let st = shared.clone();
    tokio::spawn(async move {
        loop {
            let (mut sock, _) = match listener.accept().await {
                Ok(x) => x,
                Err(_) => return,
            };
            let st = st.clone();
            tokio::spawn(async move {
                let mut buf: Vec<u8> = Vec::new();
                let mut tmp = [0u8; 4096];
                let header_end;
                loop {
                    let n = match tokio::time::timeout(Duration::from_secs(3), sock.read(&mut tmp)).await {
                        Ok(Ok(n)) if n > 0 => n,
                        _ => return,
                    };
                    buf.extend_from_slice(&tmp[..n]);
                    if let Some(pos) = find_subslice(&buf, b"\r\n\r\n") {
                        header_end = pos + 4;
                        break;
                    }
                }
                let head = String::from_utf8_lossy(&buf[..header_end]).to_string();
                let cl = head
                    .lines()
                    .find_map(|l| {
                        let lower = l.to_ascii_lowercase();
                        lower.strip_prefix("content-length:").and_then(|v| v.trim().parse::<usize>().ok())
                    })
                    .unwrap_or(0);
                while buf.len() < header_end + cl {
                    let n = match sock.read(&mut tmp).await {
                        Ok(n) if n > 0 => n,
                        _ => break,
                    };
                    buf.extend_from_slice(&tmp[..n]);
                }
                let body_end = (header_end + cl).min(buf.len());
                let body = &buf[header_end..body_end];
                let token = head.lines().find_map(|l| {
                    let lower = l.to_ascii_lowercase();
                    lower.strip_prefix("x-rrm-token:").map(|v| v.trim().to_string())
                });
                let (behavior_snapshot, delay) = {
                    let mut g = st.lock().unwrap();
                    if let Ok(v) = serde_json::from_slice::<Value>(body) {
                        g.requests.push(v);
                    }
                    if let Some(t) = token {
                        g.tokens.push(t);
                    }
                    match g.behavior.clone() {
                        Behavior::Slow(ms, r) => (Behavior::Ok(r), ms),
                        b => (b, 0),
                    }
                };
                if delay > 0 {
                    tokio::time::sleep(Duration::from_millis(delay)).await;
                }
                let (status, resp_body) = match behavior_snapshot {
                    Behavior::Ok(relay) => (
                        "200 OK",
                        json!({"api_version":"1","status":"ok","node_id":"mock","relay":relay,"reason":"regional_priority"}).to_string(),
                    ),
                    Behavior::Fallback => ("200 OK", r#"{"api_version":"1","status":"fallback","reason":"no_available_node"}"#.to_string()),
                    Behavior::InvalidJson => ("200 OK", "this-is-not-json".to_string()),
                    Behavior::Status500 => ("500 Internal Server Error", "{}".to_string()),
                    Behavior::Slow(_, _) => unreachable!(),
                };
                let resp = format!(
                    "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    status,
                    resp_body.len(),
                    resp_body
                );
                let _ = sock.write_all(resp.as_bytes()).await;
                let _ = sock.shutdown().await;
            });
        }
    });
    (addr, shared)
}

// ---------------------------------------------------------------------------------------
// Process management
// ---------------------------------------------------------------------------------------

struct ProcGuard {
    child: Child,
}

impl Drop for ProcGuard {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn pick_hbbs_port() -> u16 {
    for base in (34000u16..44000).step_by(3) {
        let tcp_ok = |p: u16| std::net::TcpListener::bind(("127.0.0.1", p)).is_ok();
        let udp_ok = |p: u16| std::net::UdpSocket::bind(("127.0.0.1", p)).is_ok();
        if tcp_ok(base) && tcp_ok(base - 1) && tcp_ok(base + 2) && udp_ok(base) {
            return base;
        }
    }
    panic!("no free hbbs port triplet found");
}

fn free_port() -> u16 {
    let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    l.local_addr().unwrap().port()
}

struct Hbbs {
    _guard: ProcGuard,
    port: u16,
    pk: String,
    dir: PathBuf,
    log: PathBuf,
}

struct Harness {
    hbbs_bin: PathBuf,
    db_template: PathBuf,
    tmp_root: PathBuf,
    keep: bool,
    manager: Option<PathBuf>,
    relay_list: String,
    failures: Vec<String>,
    passed: usize,
}

impl Harness {
    async fn start_hbbs(&self, name: &str, hook_env: &[(&str, &str)]) -> Result<Hbbs, String> {
        let dir = self.tmp_root.join(name);
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
        let db = dir.join("db_v2.sqlite3");
        std::fs::copy(&self.db_template, &db).map_err(|e| format!("copy db template: {}", e))?;
        let port = pick_hbbs_port();
        let log_path = dir.join("hbbs.log");
        let log_file = std::fs::File::create(&log_path).map_err(|e| e.to_string())?;
        let log_err = log_file.try_clone().map_err(|e| e.to_string())?;
        let mut cmd = Command::new(&self.hbbs_bin);
        cmd.args(["-p", &port.to_string(), "-r", &self.relay_list])
            .current_dir(&dir)
            .env("TEST_HBBS", "no")
            .env("RUST_LOG", std::env::var("RRM_HARNESS_LOG").unwrap_or_else(|_| "info".to_string()))
            .stdout(Stdio::from(log_file))
            .stderr(Stdio::from(log_err));
        for (k, v) in hook_env {
            cmd.env(k, v);
        }
        let child = cmd.spawn().map_err(|e| format!("spawn hbbs: {}", e))?;
        let guard = ProcGuard { child };
        // Wait for the TCP listener.
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            if TcpStream::connect(("127.0.0.1", port)).await.is_ok() {
                break;
            }
            if Instant::now() > deadline {
                let log = std::fs::read_to_string(&log_path).unwrap_or_default();
                return Err(format!("hbbs did not start on port {}; log tail: {}", port, tail(&log)));
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
        // Wait for the generated public key file.
        let pk_path = dir.join("id_ed25519.pub");
        let deadline = Instant::now() + Duration::from_secs(3);
        let pk = loop {
            if let Ok(s) = std::fs::read_to_string(&pk_path) {
                let s = s.trim().to_string();
                if !s.is_empty() {
                    break s;
                }
            }
            if Instant::now() > deadline {
                return Err("id_ed25519.pub was not generated".to_string());
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        };
        Ok(Hbbs { _guard: guard, port, pk, dir, log: log_path })
    }

    fn check(&mut self, name: &str, result: Result<String, String>) {
        match result {
            Ok(msg) => {
                self.passed += 1;
                println!("[PASS] {} — {}", name, msg);
            }
            Err(e) => {
                self.failures.push(format!("{}: {}", name, e));
                println!("[FAIL] {} — {}", name, e);
            }
        }
    }
}

fn tail(log: &str) -> String {
    let lines: Vec<&str> = log.lines().rev().take(8).collect();
    lines.into_iter().rev().collect::<Vec<_>>().join(" | ")
}

// ---------------------------------------------------------------------------------------
// Fake RustDesk peers
// ---------------------------------------------------------------------------------------

struct Negotiation {
    relay_b: String,
    relay_a: String,
    elapsed: Duration,
    kind: &'static str,
}

async fn negotiate(port: u16, pk: &str, b_bind_ip: &str) -> Result<Negotiation, String> {
    negotiate_round(port, pk, b_bind_ip, 1).await
}

/// `round` varies the peer id so repeated negotiations against one hbbs instance do not
/// trip the official RegisterPk rate limit (TOO_FREQUENT).
async fn negotiate_round(port: u16, pk: &str, b_bind_ip: &str, round: usize) -> Result<Negotiation, String> {
    let b_id = format!("BBBBBBB{}", (round % 9) + 1);
    let b_sock = UdpSocket::bind(format!("{}:0", b_bind_ip))
        .await
        .map_err(|e| format!("bind B udp on {}: {}", b_bind_ip, e))?;
    let hbbs_udp = format!("127.0.0.1:{}", port);

    // 1. B registers its address with hbbs over UDP (official RegisterPeer).
    let mut reg = RendezvousMessage::new();
    reg.set_register_peer(RegisterPeer { id: b_id.to_string(), serial: 0, ..Default::default() });
    b_sock
        .send_to(&reg.write_to_bytes().unwrap(), &hbbs_udp)
        .await
        .map_err(|e| format!("send RegisterPeer: {}", e))?;
    let mut buf = vec![0u8; 4096];
    let deadline = Instant::now() + Duration::from_millis(1500);
    loop {
        let remain = deadline.saturating_duration_since(Instant::now());
        if remain.is_zero() {
            return Err("no RegisterPeerResponse from hbbs".to_string());
        }
        let (n, _) = tokio::time::timeout(remain, b_sock.recv_from(&mut buf))
            .await
            .map_err(|_| "register response timeout".to_string())?
            .map_err(|e| e.to_string())?;
        if let Ok(m) = RendezvousMessage::parse_from_bytes(&buf[..n]) {
            if matches!(m.union, Some(rendezvous_message::Union::RegisterPeerResponse(_))) {
                break;
            }
        }
    }

    // 1b. B publishes its public key (official RegisterPk), which is what creates the peer
    // entry in hbbs' PeerMap with the registered socket address and registration timestamp.
    let mut rk = RegisterPk::new();
    rk.id = b_id.to_string();
    rk.uuid = hbb_common::bytes::Bytes::from(vec![7u8; 16]);
    rk.pk = hbb_common::bytes::Bytes::from(vec![9u8; 32]);
    let mut reg_pk_msg = RendezvousMessage::new();
    reg_pk_msg.set_register_pk(rk);
    b_sock
        .send_to(&reg_pk_msg.write_to_bytes().unwrap(), &hbbs_udp)
        .await
        .map_err(|e| format!("send RegisterPk: {}", e))?;
    let deadline = Instant::now() + Duration::from_millis(1500);
    loop {
        let remain = deadline.saturating_duration_since(Instant::now());
        if remain.is_zero() {
            return Err("no RegisterPkResponse from hbbs".to_string());
        }
        let (n, _) = tokio::time::timeout(remain, b_sock.recv_from(&mut buf))
            .await
            .map_err(|_| "register pk response timeout".to_string())?
            .map_err(|e| e.to_string())?;
        if let Ok(m) = RendezvousMessage::parse_from_bytes(&buf[..n]) {
            if let Some(rendezvous_message::Union::RegisterPkResponse(resp)) = m.union {
                if resp.result.enum_value() != Ok(register_pk_response::Result::OK) {
                    return Err(format!("RegisterPk rejected: {:?}", resp.result));
                }
                break;
            }
        }
    }

    // 2. A (controller) opens a TCP connection and sends PunchHoleRequest for B.
    // hbbs binds a dual-stack `::` socket when IPv6 is available and falls back to an
    // IPv4-only socket otherwise (GitHub Actions runners disable IPv6). Probe both
    // loopback families so the harness works on either.
    let mut a = match FramedStream::new(format!("[::1]:{}", port), None, 1000).await {
        Ok(s) => s,
        Err(_) => FramedStream::new(format!("127.0.0.1:{}", port), None, 2000)
            .await
            .map_err(|e| format!("A tcp connect (both ::1 and 127.0.0.1 failed): {}", e))?,
    };
    let mut phr = PunchHoleRequest::new();
    phr.id = b_id.to_string();
    phr.licence_key = pk.to_string();
    phr.version = "1.5.5".to_string();
    let mut m = RendezvousMessage::new();
    m.set_punch_hole_request(phr);
    let start = Instant::now();
    a.send(&m).await.map_err(|e| format!("send PunchHoleRequest: {}", e))?;

    // 3. B receives PunchHole (or FetchLocalAddr for same-intranet) and echoes relay_server.
    let deadline = Instant::now() + Duration::from_millis(2500);
    let remain = deadline.saturating_duration_since(Instant::now());
    let (n, _) = tokio::time::timeout(remain, b_sock.recv_from(&mut buf))
        .await
        .map_err(|_| "B did not receive PunchHole/FetchLocalAddr".to_string())?
        .map_err(|e| e.to_string())?;
    let parsed = RendezvousMessage::parse_from_bytes(&buf[..n]).map_err(|e| format!("parse B msg: {}", e))?;
    let (relay_b, reply, kind): (String, RendezvousMessage, &'static str) = match parsed.union {
        Some(rendezvous_message::Union::PunchHole(ph)) => {
            let relay = ph.relay_server.clone();
            let mut sent = PunchHoleSent::new();
            sent.socket_addr = ph.socket_addr.clone();
            sent.id = b_id.to_string();
            sent.relay_server = relay.clone();
            sent.nat_type = NatType::UNKNOWN_NAT.into();
            sent.version = "1.5.5".to_string();
            let mut msg = RendezvousMessage::new();
            msg.set_punch_hole_sent(sent);
            (relay, msg, "PunchHole->PunchHoleSent")
        }
        Some(rendezvous_message::Union::FetchLocalAddr(fla)) => {
            let relay = fla.relay_server.clone();
            let mut la = LocalAddr::new();
            la.socket_addr = fla.socket_addr.clone();
            la.id = b_id.to_string();
            la.relay_server = relay.clone();
            la.version = "1.5.5".to_string();
            let mut msg = RendezvousMessage::new();
            msg.set_local_addr(la);
            (relay, msg, "FetchLocalAddr->LocalAddr")
        }
        _ => return Err("unexpected message for B from hbbs".to_string()),
    };

    // 4. B answers hbbs over TCP.
    let mut b_tcp = FramedStream::new(format!("127.0.0.1:{}", port), None, 2000)
        .await
        .map_err(|e| format!("B tcp connect: {}", e))?;
    b_tcp.send(&reply).await.map_err(|e| format!("B send reply: {}", e))?;

    // 5. A waits for PunchHoleResponse carrying the relay.
    let deadline = Instant::now() + Duration::from_millis(2500);
    loop {
        let remain = deadline.saturating_duration_since(Instant::now());
        if remain.is_zero() {
            return Err("A did not receive PunchHoleResponse".to_string());
        }
        match a.next_timeout(remain.as_millis() as u64).await {
            Some(Ok(bytes)) => {
                if let Ok(msg) = RendezvousMessage::parse_from_bytes(&bytes) {
                    if let Some(rendezvous_message::Union::PunchHoleResponse(resp)) = msg.union {
                        if resp.relay_server.is_empty() {
                            return Err(format!("PunchHoleResponse without relay_server (failure={:?})", resp.failure));
                        }
                        return Ok(Negotiation {
                            relay_b,
                            relay_a: resp.relay_server,
                            elapsed: start.elapsed(),
                            kind,
                        });
                    }
                }
            }
            Some(Err(e)) => return Err(format!("A read error: {}", e)),
            None => return Err("A read timeout".to_string()),
        }
    }
}

fn is_official(relay: &str) -> bool {
    relay == RELAY_A || relay == RELAY_B
}

fn expect_same(result: Result<Negotiation, String>, expected: Option<&str>, max_elapsed: Option<Duration>) -> Result<String, String> {
    let n = result?;
    if n.relay_a != n.relay_b {
        return Err(format!(
            "peers disagree: A got {:?}, B got {:?} ({}), elapsed {:?}",
            n.relay_a, n.relay_b, n.kind, n.elapsed
        ));
    }
    if let Some(exp) = expected {
        if n.relay_a != exp {
            return Err(format!("expected relay {:?}, got {:?} ({}), elapsed {:?}", exp, n.relay_a, n.kind, n.elapsed));
        }
    } else if !is_official(&n.relay_a) {
        return Err(format!("expected an official relay from -r list, got {:?}", n.relay_a));
    }
    if let Some(limit) = max_elapsed {
        if n.elapsed > limit {
            return Err(format!("negotiation took {:?}, expected <= {:?}", n.elapsed, limit));
        }
    }
    Ok(format!(
        "both peers got {:?} via {} in {:.1} ms",
        n.relay_a,
        n.kind,
        n.elapsed.as_secs_f64() * 1000.0
    ))
}

// ---------------------------------------------------------------------------------------
// Minimal HTTP client for manager readiness / status
// ---------------------------------------------------------------------------------------

async fn http_get(addr: SocketAddr, path: &str) -> Result<(u16, String), String> {
    let mut s = TcpStream::connect(addr).await.map_err(|e| e.to_string())?;
    let req = format!("GET {} HTTP/1.1\r\nHost: {}\r\nConnection: close\r\n\r\n", path, addr);
    s.write_all(req.as_bytes()).await.map_err(|e| e.to_string())?;
    let mut out = Vec::new();
    let _ = tokio::time::timeout(Duration::from_secs(2), s.read_to_end(&mut out)).await;
    let text = String::from_utf8_lossy(&out).to_string();
    let status = text
        .lines()
        .next()
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|c| c.parse::<u16>().ok())
        .unwrap_or(0);
    let body = text.split("\r\n\r\n").nth(1).unwrap_or("").to_string();
    Ok((status, body))
}

async fn spawn_dummy_relay(addr: &str) -> Result<tokio::task::JoinHandle<()>, String> {
    let listener = TcpListener::bind(addr).await.map_err(|e| format!("bind dummy relay {}: {}", addr, e))?;
    let handle = tokio::spawn(async move {
        loop {
            match listener.accept().await {
                Ok((sock, _)) => {
                    drop(sock);
                }
                Err(_) => return,
            }
        }
    });
    Ok(handle)
}

// ---------------------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------------------

async fn mock_scenario(
    h: &mut Harness,
    name: &str,
    behavior: Behavior,
    extra_env: &[(&str, &str)],
    expect: Option<&str>,
    max_elapsed: Option<Duration>,
    verify: impl FnOnce(&Shared) -> Result<String, String>,
) {
    let (mock_addr, shared) = start_mock(behavior).await;
    let mut env: Vec<(String, String)> = vec![
        ("RRM_HOOK_ENDPOINT".into(), format!("http://{}", mock_addr)),
        ("RRM_HOOK_TIMEOUT_MS".into(), "30".into()),
        ("RRM_HOOK_FAILURE_THRESHOLD".into(), "3".into()),
        ("RRM_HOOK_COOLDOWN_MS".into(), "200".into()),
    ];
    for (k, v) in extra_env {
        env.push((k.to_string(), v.to_string()));
    }
    let env_ref: Vec<(&str, &str)> = env.iter().map(|(k, v)| (k.as_str(), v.as_str())).collect();
    let res = match h.start_hbbs(name, &env_ref).await {
        Ok(hbbs) => {
            let r = expect_same(negotiate(hbbs.port, &hbbs.pk, "127.0.0.1").await, expect, max_elapsed);
            if !h.keep {
                let _ = std::fs::remove_dir_all(&hbbs.dir);
            }
            r
        }
        Err(e) => Err(e),
    };
    let outcome = res.and_then(|msg| {
        let extra = verify(&shared)?;
        Ok(format!("{}; {}", msg, extra))
    });
    h.check(name, outcome);
}

async fn real_manager_scenario(h: &mut Harness) -> bool {
    let mgr_bin = match &h.manager {
        Some(p) => p.clone(),
        None => {
            println!("[SKIP] real-manager — --manager not provided");
            return true;
        }
    };
    let _ra = match spawn_dummy_relay(RELAY_A).await {
        Ok(g) => g,
        Err(e) => {
            h.check("real-manager", Err(e));
            return false;
        }
    };
    let _rb = match spawn_dummy_relay(RELAY_B).await {
        Ok(g) => g,
        Err(e) => {
            h.check("real-manager", Err(e));
            return false;
        }
    };
    let dir = h.tmp_root.join("real-manager");
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    let mgr_port = free_port();
    let token = "harness-secret-token";
    let db_path = dir.join("missing-GeoLite2.mmdb");
    let cfg = format!(
        r#"version: 1
server:
  enabled: true
  listen: "127.0.0.1:{port}"
  log_level: info
hook:
  timeout_ms: 30
  max_timeout_ms: 50
  fallback: official
health:
  interval_seconds: 1
  timeout_ms: 500
  failure_threshold: 3
  recovery_threshold: 2
  max_concurrency: 8
geoip:
  database: "{db}"
  auto_update: false
  cache_ttl_seconds: 60
  cache_size: 256
  overrides:
    - cidr: "127.0.0.0/8"
      country: TH
scheduler:
  strategy: geo_weighted
  default_node: sg-01
  weights:
    geography: 70
    health: 20
    node_weight: 10
nodes:
  - id: sg-01
    name: "SG relay"
    address: {relay_a}
    country: SG
    enabled: true
    weight: 100
    priority: 10
  - id: my-01
    name: "MY relay"
    address: {relay_b}
    country: MY
    enabled: true
    weight: 100
    priority: 10
regional_cost:
  TH:
    sg-01: 25
    my-01: 20
logging:
  file: none
  retention_days: 1
  max_total_size_mb: 10
  anonymize_ip: true
"#,
        port = mgr_port,
        db = db_path.display(),
        relay_a = RELAY_A,
        relay_b = RELAY_B
    );
    let cfg_path = dir.join("config.yaml");
    std::fs::write(&cfg_path, cfg).unwrap();
    let mgr_log = dir.join("manager.log");
    let log_file = std::fs::File::create(&mgr_log).unwrap();
    let log_err = log_file.try_clone().unwrap();
    let child = match Command::new(&mgr_bin)
        .arg("-config")
        .arg(&cfg_path)
        .env("RRM_ADMIN_PASSWORD", "harness-admin-password-1")
        .env("RRM_HOOK_TOKEN", token)
        .env("RRM_VERSIONS_FILE", dir.join("versions.json"))
        .stdout(Stdio::from(log_file))
        .stderr(Stdio::from(log_err))
        .spawn()
    {
        Ok(c) => c,
        Err(e) => {
            h.check("real-manager", Err(format!("spawn relay-manager: {}", e)));
            return false;
        }
    };
    let mut mgr_guard = ProcGuard { child };
    let mgr_addr: SocketAddr = format!("127.0.0.1:{}", mgr_port).parse().unwrap();

    // Wait until the manager is ready and both nodes are online.
    let deadline = Instant::now() + Duration::from_secs(10);
    let mut ready = false;
    while Instant::now() < deadline {
        if let Ok((200, body)) = http_get(mgr_addr, "/readyz").await {
            if body.contains("\"ready\"") {
                ready = true;
                break;
            }
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    if !ready {
        let log = std::fs::read_to_string(&mgr_log).unwrap_or_default();
        h.check("real-manager", Err(format!("manager not ready; log tail: {}", tail(&log))));
        return false;
    }
    // health interval 1s; wait for at least two probe cycles so both nodes are Online.
    tokio::time::sleep(Duration::from_millis(2600)).await;

    let hook_env = [
        ("RRM_HOOK_ENDPOINT", format!("http://{}", mgr_addr)),
        ("RRM_HOOK_TOKEN", token.to_string()),
        ("RRM_HOOK_TIMEOUT_MS", "30".to_string()),
        ("RRM_HOOK_FAILURE_THRESHOLD", "3".to_string()),
    ];
    let env_ref: Vec<(&str, &str)> = hook_env.iter().map(|(k, v)| (*k, v.as_str())).collect();

    // Scenario A: real manager selects my-01 (TH->TH: geo 20 < 25).
    let result = match h.start_hbbs("real-manager-a", &env_ref).await {
        Ok(hbbs) => {
            let r = expect_same(negotiate(hbbs.port, &hbbs.pk, "127.0.0.1").await, Some(RELAY_B), None);
            if !h.keep {
                let _ = std::fs::remove_dir_all(&hbbs.dir);
            }
            r
        }
        Err(e) => Err(e),
    };
    let outcome = result.and_then(|msg| {
        let log = std::fs::read_to_string(&mgr_log).unwrap_or_default();
        if !log.contains("relay manager started") {
            return Err("manager startup log line missing".to_string());
        }
        Ok(format!("{} (real Go manager, geo override TH->TH, node my-01 cost 20 < 25)", msg))
    });
    h.check("real-manager-selects-my-01", outcome);

    // Scenario B: kill the manager -> hbbs must fall back to official relay selection.
    let _ = mgr_guard.child.kill();
    let _ = mgr_guard.child.wait();
    let result = match h.start_hbbs("real-manager-b", &env_ref).await {
        Ok(hbbs) => {
            let r = expect_same(negotiate(hbbs.port, &hbbs.pk, "127.0.0.1").await, None, None);
            if !h.keep {
                let _ = std::fs::remove_dir_all(&hbbs.dir);
            }
            r
        }
        Err(e) => Err(e),
    };
    h.check("real-manager-down-falls-back-official", result);
    drop(_ra);
    drop(_rb);
    if !h.keep {
        let _ = std::fs::remove_dir_all(&dir);
    }
    true
}

async fn run(h: &mut Harness) {
    // 1. Manager selects trusted relay RELAY_B (not the official rotation default) with token.
    mock_scenario(
        h,
        "mock-ok-trusted-relay",
        Behavior::Ok(RELAY_B.to_string()),
        &[("RRM_HOOK_TOKEN", "secret-123")],
        Some(RELAY_B),
        None,
        |shared| {
            let g = shared.lock().unwrap();
            let req = g.requests.first().ok_or("manager received no request")?;
            if req.get("source_ip").and_then(|v| v.as_str()).is_none() || req.get("target_ip").and_then(|v| v.as_str()).is_none() {
                return Err(format!("request missing source_ip/target_ip: {}", req));
            }
            if req.get("request_id").and_then(|v| v.as_str()).unwrap_or("").is_empty() {
                return Err("request missing request_id".to_string());
            }
            if g.tokens.first().map(|s| s.as_str()) != Some("secret-123") {
                return Err(format!("hook token header mismatch: {:?}", g.tokens));
            }
            Ok("request fields + X-RRM-Token verified".to_string())
        },
    )
    .await;

    // 2. Manager returns a relay outside the official -r list -> rejected, official used.
    mock_scenario(
        h,
        "mock-untrusted-relay-rejected",
        Behavior::Ok("evil.example.com:21117".to_string()),
        &[],
        None,
        None,
        |_| Ok("untrusted relay rejected".to_string()),
    )
    .await;

    // 3. Manager explicitly reports fallback -> official.
    mock_scenario(h, "mock-fallback-status", Behavior::Fallback, &[], None, None, |_| Ok("fallback reason".to_string())).await;

    // 4. Malformed JSON -> official.
    mock_scenario(h, "mock-invalid-json", Behavior::InvalidJson, &[], None, None, |_| Ok("invalid response rejected".to_string())).await;

    // 5. HTTP 500 -> official.
    mock_scenario(h, "mock-http-500", Behavior::Status500, &[], None, None, |_| Ok("HTTP error handled".to_string())).await;

    // 6. Slow manager (250ms) -> hook timeout 30ms -> official, fast response.
    mock_scenario(
        h,
        "mock-slow-timeout",
        Behavior::Slow(250, RELAY_B.to_string()),
        &[],
        None,
        Some(Duration::from_millis(150)),
        |_| Ok("hook timeout bounded wait".to_string()),
    )
    .await;

    // 7. Dead endpoint (connection refused) -> official.
    {
        let dead_port = free_port();
        let endpoint = format!("http://127.0.0.1:{}", dead_port);
        let env = [("RRM_HOOK_ENDPOINT", endpoint.as_str())];
        let res = match h.start_hbbs("mock-conn-refused", &env).await {
            Ok(hbbs) => {
                let r = expect_same(negotiate(hbbs.port, &hbbs.pk, "127.0.0.1").await, None, Some(Duration::from_millis(150)));
                if !h.keep {
                    let _ = std::fs::remove_dir_all(&hbbs.dir);
                }
                r
            }
            Err(e) => Err(e),
        };
        h.check("mock-connection-refused", res);
    }

    // 8. Hook disabled -> official and no manager request at all.
    {
        let (mock_addr, shared) = start_mock(Behavior::Ok(RELAY_B.to_string())).await;
        let endpoint = format!("http://{}", mock_addr);
        let env = [("RRM_HOOK_ENDPOINT", endpoint.as_str()), ("RRM_HOOK_ENABLED", "0")];
        let res = match h.start_hbbs("hook-disabled", &env).await {
            Ok(hbbs) => {
                let r = expect_same(negotiate(hbbs.port, &hbbs.pk, "127.0.0.1").await, None, None);
                if !h.keep {
                    let _ = std::fs::remove_dir_all(&hbbs.dir);
                }
                r
            }
            Err(e) => Err(e),
        }
        .and_then(|msg| {
            let n = shared.lock().unwrap().requests.len();
            if n != 0 {
                return Err(format!("disabled hook still sent {} request(s)", n));
            }
            Ok(format!("{}; 0 manager requests", msg))
        });
        h.check("hook-disabled-official-only", res);
    }

    // 9. Real Go manager + real patched hbbs, then manager killed.
    real_manager_scenario(h).await;
}

#[tokio::main(flavor = "current_thread")]
async fn main() {
    // Ensure any panic is printed to stdout as well as stderr, so CI logs always
    // contain the failure trace even when only stdout is captured reliably.
    std::panic::set_hook(Box::new(|info| {
        let location = info
            .location()
            .map(|l| format!("{}:{}", l.file(), l.line()))
            .unwrap_or_else(|| "<unknown>".to_string());
        let payload = if let Some(s) = info.payload().downcast_ref::<&str>() {
            (*s).to_string()
        } else if let Some(s) = info.payload().downcast_ref::<String>() {
            s.clone()
        } else {
            "<non-string panic payload>".to_string()
        };
        eprintln!("[HARNESS PANIC] {} at {}", payload, location);
        println!("[HARNESS PANIC] {} at {}", payload, location);
    }));

    let args: Vec<String> = std::env::args().collect();
    let mut hbbs_bin = None;
    let mut db = None;
    let mut manager = None;
    let mut keep = false;
    let mut geo_pairs: Vec<(String, String, String)> = Vec::new();
    let mut mgr_port: Option<u16> = None;
    let mut relay_list: Option<String> = None;
    let mut geo_repeat: Option<usize> = None;
    let mut i = 1;
    while i < args.len() {
        match args[i].as_str() {
            "--hbbs" => {
                hbbs_bin = args.get(i + 1).cloned();
                i += 2;
            }
            "--db" => {
                db = args.get(i + 1).cloned();
                i += 2;
            }
            "--manager" => {
                manager = args.get(i + 1).cloned();
                i += 2;
            }
            "--keep" => {
                keep = true;
                i += 1;
            }
            "--manager-port" => {
                mgr_port = args.get(i + 1).and_then(|v| v.parse().ok());
                i += 2;
            }
            "--relay-list" => {
                relay_list = args.get(i + 1).cloned();
                i += 2;
            }
            "--geo-repeat" => {
                geo_repeat = args.get(i + 1).and_then(|v| v.parse::<usize>().ok()).filter(|n| *n > 0);
                i += 2;
            }
            // --geo <tag>|<bind_ip>|<expected_relay> : run only per-geo negotiation scenarios
            // against an externally started real manager (--manager-port), one patched hbbs per pair.
            "--geo" => {
                let spec = args.get(i + 1).cloned().unwrap_or_default();
                let parts: Vec<&str> = spec.split('|').collect();
                if parts.len() != 3 {
                    eprintln!("invalid --geo spec, want tag|bind_ip|expected_relay");
                    std::process::exit(2);
                }
                geo_pairs.push((parts[0].to_string(), parts[1].to_string(), parts[2].to_string()));
                i += 2;
            }
            other => {
                eprintln!("unknown argument: {}", other);
                std::process::exit(2);
            }
        }
    }
    let hbbs_bin = PathBuf::from(hbbs_bin.unwrap_or_else(|| {
        eprintln!("usage: rrm-compat-harness --hbbs <patched hbbs> --db <db_v2.sqlite3> [--manager <relay-manager>] [--keep]");
        std::process::exit(2);
    }));
    let db = PathBuf::from(db.unwrap_or_else(|| {
        eprintln!("--db <path to db_v2.sqlite3 template> is required");
        std::process::exit(2);
    }));
    let tmp_root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../tmp");
    std::fs::create_dir_all(&tmp_root).unwrap();
    let mut h = Harness {
        hbbs_bin,
        db_template: db,
        tmp_root,
        keep,
        manager: manager.map(PathBuf::from),
        relay_list: relay_list.unwrap_or_else(|| RELAY_LIST.to_string()),
        failures: Vec::new(),
        passed: 0,
    };
    if !geo_pairs.is_empty() {
        let mgr_port = match mgr_port {
            Some(p) => p,
            None => {
                eprintln!("--manager-port is required together with --geo");
                std::process::exit(2);
            }
        };
        let endpoint = format!("http://127.0.0.1:{}", mgr_port);
        let env = [("RRM_HOOK_ENDPOINT", endpoint.as_str())];
        for (tag, bind_ip, expect) in &geo_pairs {
            let official: Vec<String> = h.relay_list.split(',').map(|x| x.trim().to_string()).collect();
            let repeat = geo_repeat.unwrap_or(1);
            let res = match h.start_hbbs(&format!("geo-{}", tag), &env).await {
                Ok(hbbs) => {
                    let mut results: Vec<String> = Vec::new();
                    let mut first_err: Option<String> = None;
                    for round in 1..=repeat {
                        match negotiate_round(hbbs.port, &hbbs.pk, bind_ip, round).await {
                            Ok(n) => {
                                let check = if n.relay_a != n.relay_b {
                                    Err(format!("peers disagree: A got {:?}, B got {:?}", n.relay_a, n.relay_b))
                                } else if expect == "OFFICIAL" {
                                    if !official.iter().any(|o| o == &n.relay_a) {
                                        Err(format!("expected an official relay from {:?}, got {:?}", official, n.relay_a))
                                    } else {
                                        Ok(format!("round {}: official fallback {:?} in {:.1} ms", round, n.relay_a, n.elapsed.as_secs_f64()*1000.0))
                                    }
                                } else if n.relay_a != *expect {
                                    Err(format!("round {}: expected relay {:?}, got {:?} ({:.1} ms)", round, expect, n.relay_a, n.elapsed.as_secs_f64()*1000.0))
                                } else {
                                    Ok(format!("round {}: {:?} via {} in {:.1} ms", round, n.relay_a, n.kind, n.elapsed.as_secs_f64()*1000.0))
                                };
                                match check {
                                    Ok(m) => results.push(m),
                                    Err(e) => { first_err = Some(e); break; }
                                }
                            }
                            Err(e) => { first_err = Some(format!("round {}: {}", round, e)); break; }
                        }
                    }
                    let r = match first_err {
                        Some(e) => Err(e),
                        None => Ok(results.join("; ")),
                    };
                    if !h.keep {
                        let _ = std::fs::remove_dir_all(&hbbs.dir);
                    }
                    r
                }
                Err(e) => Err(e),
            };
            h.check(&format!("geo-pair-{}", tag), res);
        }
        println!();
        println!("geo harness: {} passed, {} failed", h.passed, h.failures.len());
        if !h.failures.is_empty() {
            std::process::exit(1);
        }
        return;
    }
    run(&mut h).await;
    println!();
    println!("compatibility harness: {} passed, {} failed", h.passed, h.failures.len());
    if !h.failures.is_empty() {
        for f in &h.failures {
            println!("  FAILED: {}", f);
        }
        std::process::exit(1);
    }
}
