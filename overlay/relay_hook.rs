//! Rust Relay Hook — minimal adapter between official hbbs and the external Go Relay Manager.
//!
//! Responsibilities (and ONLY these):
//!   1. carry both peers' trusted socket addresses to the manager (local HTTP API v1)
//!   2. validate the manager's answer against the official trusted relay list
//!   3. fall back to the official selection on timeout, error, fallback or invalid data
//!   4. bounded concurrency, circuit breaker, throttled logging and counters
//!
//! No GeoIP, node management, health checking or scheduling logic lives here.
//!
//! Configuration (environment variables, read once at first use):
//!   RRM_HOOK_ENABLED            "0"/"false"/"off" disables the hook (official behavior only)
//!   RRM_HOOK_ENDPOINT           manager base URL, default http://127.0.0.1:18080
//!   RRM_HOOK_TOKEN              optional shared token sent as X-RRM-Token
//!   RRM_HOOK_TIMEOUT_MS         per-request timeout, default 30, capped by max timeout (50)
//!   RRM_HOOK_MAX_TIMEOUT_MS     hard ceiling for the timeout, default 50, <= 50
//!   RRM_HOOK_FAILURE_THRESHOLD  consecutive failures that open the circuit, default 3
//!   RRM_HOOK_COOLDOWN_MS        base circuit-open duration, default 5000 (x2 backoff, cap x8)
//!   RRM_HOOK_MAX_INFLIGHT       max concurrent manager requests, default 64

use hbb_common::log::{debug, info, warn};
use hbb_common::tokio;
use hbb_common::tokio::sync::Semaphore;
use serde_json::Value;
use std::net::IpAddr;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

/// Version of this hook module (reported in logs and build manifests).
pub const HOOK_VERSION: &str = "1.0.0";
/// Local HTTP API version spoken by this hook.
pub const HOOK_API_VERSION: &str = "1";

const DEFAULT_ENDPOINT: &str = "http://127.0.0.1:18080";
const DEFAULT_TIMEOUT_MS: u64 = 30;
const HARD_MAX_TIMEOUT_MS: u64 = 50;
const DEFAULT_FAILURE_THRESHOLD: u32 = 3;
const DEFAULT_COOLDOWN_MS: u64 = 5_000;
const DEFAULT_MAX_INFLIGHT: usize = 64;
const MAX_RESPONSE_BYTES: usize = 2048;
const MAX_RELAY_LEN: usize = 255;
const MAX_DETAIL_LEN: usize = 120;
const DEFAULT_RELAY_PORT: u16 = 21117;
const LOG_THROTTLE_MS: u64 = 5_000;

// ---------------------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------------------

#[derive(Clone)]
struct HookConfig {
    enabled: bool,
    endpoint: String,
    token: String,
    timeout: Duration,
    failure_threshold: u32,
    cooldown: Duration,
    max_inflight: usize,
    client: Option<reqwest::Client>,
}

fn env_u64(name: &str, default: u64) -> u64 {
    std::env::var(name)
        .ok()
        .and_then(|v| v.trim().parse::<u64>().ok())
        .unwrap_or(default)
}

impl HookConfig {
    fn from_env() -> Self {
        let enabled = match std::env::var("RRM_HOOK_ENABLED") {
            Ok(v) => !matches!(
                v.trim().to_ascii_lowercase().as_str(),
                "0" | "false" | "no" | "off"
            ),
            Err(_) => true,
        };
        let endpoint = std::env::var("RRM_HOOK_ENDPOINT")
            .ok()
            .map(|v| v.trim().to_string())
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| DEFAULT_ENDPOINT.to_string());
        let endpoint = endpoint.trim_end_matches('/').to_string();
        let token = std::env::var("RRM_HOOK_TOKEN").unwrap_or_default();
        let max_timeout_ms = env_u64("RRM_HOOK_MAX_TIMEOUT_MS", HARD_MAX_TIMEOUT_MS)
            .clamp(1, HARD_MAX_TIMEOUT_MS);
        let timeout_ms = env_u64("RRM_HOOK_TIMEOUT_MS", DEFAULT_TIMEOUT_MS)
            .clamp(1, max_timeout_ms);
        let failure_threshold =
            env_u64("RRM_HOOK_FAILURE_THRESHOLD", DEFAULT_FAILURE_THRESHOLD as u64).clamp(1, 100) as u32;
        let cooldown_ms = env_u64("RRM_HOOK_COOLDOWN_MS", DEFAULT_COOLDOWN_MS).clamp(100, 600_000);
        let max_inflight = env_u64("RRM_HOOK_MAX_INFLIGHT", DEFAULT_MAX_INFLIGHT as u64)
            .clamp(1, 1024) as usize;
        Self::build(enabled, endpoint, token, timeout_ms, failure_threshold, cooldown_ms, max_inflight)
    }

    fn build(
        enabled: bool,
        endpoint: String,
        token: String,
        timeout_ms: u64,
        failure_threshold: u32,
        cooldown_ms: u64,
        max_inflight: usize,
    ) -> Self {
        let timeout = Duration::from_millis(timeout_ms);
        let client = if enabled && (endpoint.starts_with("http://") || endpoint.starts_with("https://")) {
            // The overall deadline is enforced by a single outer tokio::time::timeout in
            // Hook::select, so connect/read failures and deadline expiry are classified
            // deterministically and the future is dropped immediately on expiry.
            reqwest::Client::builder()
                .no_proxy()
                .pool_max_idle_per_host(max_inflight)
                .pool_idle_timeout(Some(Duration::from_secs(60)))
                .connect_timeout(timeout)
                .build()
                .ok()
        } else {
            None
        };
        Self {
            enabled,
            endpoint,
            token,
            timeout,
            failure_threshold,
            cooldown: Duration::from_millis(cooldown_ms),
            max_inflight,
            client,
        }
    }
}

// ---------------------------------------------------------------------------------------
// Stats, circuit breaker and log throttling
// ---------------------------------------------------------------------------------------

#[derive(Default)]
struct Stats {
    requests: AtomicU64,
    ok: AtomicU64,
    fallback_disabled: AtomicU64,
    fallback_circuit: AtomicU64,
    fallback_busy: AtomicU64,
    fallback_timeout: AtomicU64,
    fallback_error: AtomicU64,
    fallback_invalid: AtomicU64,
    fallback_manager: AtomicU64,
}

const TH_CIRCUIT: usize = 0;
const TH_TIMEOUT: usize = 1;
const TH_ERROR: usize = 2;
const TH_INVALID: usize = 3;
const TH_BUSY: usize = 4;
const TH_MANAGER: usize = 5;

struct Throttle {
    base: Instant,
    last: [AtomicU64; 6],
}

impl Throttle {
    fn new() -> Self {
        Self {
            base: Instant::now(),
            last: Default::default(),
        }
    }

    fn allow(&self, idx: usize) -> bool {
        let now = self.base.elapsed().as_millis() as u64;
        let last = self.last[idx].load(Ordering::Relaxed);
        if last != 0 && now.saturating_sub(last) < LOG_THROTTLE_MS {
            return false;
        }
        self.last[idx].store(now.max(1), Ordering::Relaxed);
        true
    }
}

struct Breaker {
    consecutive_failures: AtomicU32,
    open_until_ms: AtomicU64,
    base: Instant,
}

impl Breaker {
    fn new() -> Self {
        Self {
            consecutive_failures: AtomicU32::new(0),
            open_until_ms: AtomicU64::new(0),
            base: Instant::now(),
        }
    }

    fn now_ms(&self) -> u64 {
        self.base.elapsed().as_millis() as u64
    }

    fn is_open(&self) -> bool {
        let until = self.open_until_ms.load(Ordering::Relaxed);
        until != 0 && self.now_ms() < until
    }

    fn on_success(&self) {
        self.consecutive_failures.store(0, Ordering::Relaxed);
        self.open_until_ms.store(0, Ordering::Relaxed);
    }

    /// Returns true when this failure opened (or re-opened) the circuit.
    fn on_failure(&self, threshold: u32, cooldown: Duration) -> bool {
        let n = self
            .consecutive_failures
            .fetch_add(1, Ordering::Relaxed)
            .saturating_add(1);
        if n >= threshold {
            let extra = (n - threshold).min(3);
            let dur = cooldown.saturating_mul(1u32 << extra);
            let until = self.now_ms().saturating_add(dur.as_millis() as u64);
            self.open_until_ms.store(until.max(1), Ordering::Relaxed);
            return true;
        }
        false
    }
}

// ---------------------------------------------------------------------------------------
// Validation helpers (pure, unit-tested)
// ---------------------------------------------------------------------------------------

fn parse_port(s: &str) -> Option<u16> {
    if s.is_empty() || s.len() > 5 || !s.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let p: u16 = s.parse().ok()?;
    if p == 0 {
        None
    } else {
        Some(p)
    }
}

/// Normalizes a relay address to lower-case `host:port`, applying the official default relay
/// port (21117) when omitted. Returns None for anything that is not a bare host/IP[:port].
fn normalize_relay(raw: &str) -> Option<String> {
    if raw.is_empty() || raw.len() > MAX_RELAY_LEN || raw.trim() != raw {
        return None;
    }
    if !raw
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-' | b':' | b'[' | b']' | b'_'))
    {
        return None;
    }
    let (host_norm, port) = if let Some(rest) = raw.strip_prefix('[') {
        let end = rest.find(']')?;
        let host = &rest[..end];
        let ip: std::net::Ipv6Addr = host.parse().ok()?;
        let after = &rest[end + 1..];
        let port = if after.is_empty() {
            DEFAULT_RELAY_PORT
        } else {
            let ps = after.strip_prefix(':')?;
            parse_port(ps)?
        };
        (format!("[{}]", ip), port)
    } else {
        if raw.matches(':').count() > 1 {
            return None; // unbracketed IPv6 literal: reject to avoid ambiguity
        }
        let (host, port) = match raw.split_once(':') {
            Some((h, ps)) => (h, parse_port(ps)?),
            None => (raw, DEFAULT_RELAY_PORT),
        };
        if host.is_empty() || host.len() > 253 {
            return None;
        }
        let lower = host.to_ascii_lowercase();
        if lower.parse::<std::net::Ipv4Addr>().is_ok() {
            (lower, port)
        } else {
            if lower.starts_with('.') || lower.ends_with('.') || lower.contains("..") {
                return None;
            }
            let valid = lower.split('.').all(|label| {
                !label.is_empty()
                    && label.len() <= 63
                    && !label.starts_with('-')
                    && !label.ends_with('-')
                    && label
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
            });
            if !valid {
                return None;
            }
            (lower, port)
        }
    };
    Some(format!("{}:{}", host_norm, port))
}

/// Validates that the candidate relay belongs to the trusted official relay list (or the
/// configured local relay IP for LAN deployments).
fn is_trusted(candidate: &str, trusted: &[String], local_ip: &str) -> bool {
    let norm = match normalize_relay(candidate) {
        Some(n) => n,
        None => return false,
    };
    if !local_ip.is_empty() {
        if let Some(local) = normalize_relay(local_ip) {
            if local == norm {
                return true;
            }
        }
    }
    trusted
        .iter()
        .any(|entry| normalize_relay(entry).map(|e| e == norm).unwrap_or(false))
}

fn scalar_string(v: &Value) -> Option<String> {
    match v {
        Value::String(s) => Some(s.clone()),
        Value::Number(n) => Some(n.to_string()),
        _ => None,
    }
}

/// Parses a manager response.
///   Ok(Some(relay)) -> manager selected a relay (still must pass is_trusted)
///   Ok(None)        -> manager explicitly reported fallback (valid answer, use official)
///   Err(reason)     -> malformed / incompatible response (counts as hook failure)
fn parse_select_response(bytes: &[u8]) -> Result<Option<String>, String> {
    let v: Value = serde_json::from_slice(bytes).map_err(|_| "invalid JSON".to_string())?;
    let api = v
        .get("api_version")
        .and_then(scalar_string)
        .unwrap_or_default();
    if api != HOOK_API_VERSION {
        return Err(format!("unsupported api_version {:?}", api));
    }
    match v.get("status").and_then(|s| s.as_str()).unwrap_or("") {
        "ok" => match v.get("relay").and_then(|s| s.as_str()) {
            Some(r) if !r.is_empty() => Ok(Some(r.to_string())),
            _ => Err("missing relay field".to_string()),
        },
        "fallback" => Ok(None),
        other => Err(format!("unexpected status {:?}", other)),
    }
}

fn sanitize_detail(s: &str) -> String {
    let cleaned: String = s
        .chars()
        .filter(|c| !c.is_control())
        .take(MAX_DETAIL_LEN)
        .collect();
    cleaned
}

// ---------------------------------------------------------------------------------------
// Hook
// ---------------------------------------------------------------------------------------

struct Hook {
    cfg: HookConfig,
    url: String,
    breaker: Breaker,
    sem: Semaphore,
    stats: Stats,
    throttle: Throttle,
    counter: AtomicU64,
}

impl Hook {
    fn from_env() -> Self {
        let cfg = HookConfig::from_env();
        if cfg.enabled {
            if cfg.client.is_some() {
                info!(
                    "rrm hook v{} enabled: endpoint={} timeout_ms={} max_inflight={} token={}",
                    HOOK_VERSION,
                    cfg.endpoint,
                    cfg.timeout.as_millis(),
                    cfg.max_inflight,
                    if cfg.token.is_empty() { "off" } else { "on" }
                );
            } else {
                warn!(
                    "rrm hook disabled: invalid endpoint {:?} (must be http:// or https://)",
                    cfg.endpoint
                );
            }
        } else {
            info!("rrm hook v{} disabled (RRM_HOOK_ENABLED=0): official relay selection only", HOOK_VERSION);
        }
        Self::new(cfg)
    }

    fn new(cfg: HookConfig) -> Self {
        let url = format!("{}/api/v1/relay/select", cfg.endpoint.trim_end_matches('/'));
        let sem = Semaphore::new(cfg.max_inflight.max(1));
        Self {
            cfg,
            url,
            breaker: Breaker::new(),
            sem,
            stats: Stats::default(),
            throttle: Throttle::new(),
            counter: AtomicU64::new(0),
        }
    }

    fn request_id(&self) -> String {
        let n = self.counter.fetch_add(1, Ordering::Relaxed);
        format!("hbbs-{}-{:x}-{}", std::process::id(), self.breaker.now_ms(), n)
    }

    fn stats_line(&self) -> String {
        let s = &self.stats;
        format!(
            "req={} ok={} timeout={} error={} invalid={} busy={} circuit={} manager_fallback={}",
            s.requests.load(Ordering::Relaxed),
            s.ok.load(Ordering::Relaxed),
            s.fallback_timeout.load(Ordering::Relaxed),
            s.fallback_error.load(Ordering::Relaxed),
            s.fallback_invalid.load(Ordering::Relaxed),
            s.fallback_busy.load(Ordering::Relaxed),
            s.fallback_circuit.load(Ordering::Relaxed),
            s.fallback_manager.load(Ordering::Relaxed),
        )
    }

    fn record_failure(&self, idx: usize, what: &str, detail: &str) {
        match idx {
            TH_TIMEOUT => self.stats.fallback_timeout.fetch_add(1, Ordering::Relaxed),
            TH_INVALID => self.stats.fallback_invalid.fetch_add(1, Ordering::Relaxed),
            _ => self.stats.fallback_error.fetch_add(1, Ordering::Relaxed),
        };
        let opened = self.breaker.on_failure(self.cfg.failure_threshold, self.cfg.cooldown);
        if opened || self.throttle.allow(idx) {
            if opened {
                warn!(
                    "rrm hook: circuit opened after repeated failures; using official relay selection during cooldown ({} ms) [{}]",
                    self.cfg.cooldown.as_millis(),
                    self.stats_line()
                );
            } else {
                warn!(
                    "rrm hook: {}: {} — falling back to official relay selection [{}]",
                    what,
                    sanitize_detail(detail),
                    self.stats_line()
                );
            }
        }
    }

    async fn call_manager(&self, pa: IpAddr, pb: IpAddr) -> Result<Option<String>, String> {
        let client = match self.cfg.client.as_ref() {
            Some(c) => c,
            None => return Err("hook client unavailable".to_string()),
        };
        let body = serde_json::json!({
            "source_ip": pa.to_string(),
            "target_ip": pb.to_string(),
            "request_id": self.request_id(),
        });
        let mut req = client
            .post(&self.url)
            .header("content-type", "application/json")
            .body(body.to_string());
        if !self.cfg.token.is_empty() {
            req = req.header("x-rrm-token", &self.cfg.token);
        }
        let mut resp = req.send().await.map_err(|e| format!("send error: {}", e.without_url()))?;
        let status = resp.status().as_u16();
        if status != 200 {
            return Err(format!("unexpected HTTP status {}", status));
        }
        if let Some(len) = resp.content_length() {
            if len as usize > MAX_RESPONSE_BYTES {
                return Err("response too large".to_string());
            }
        }
        let mut buf: Vec<u8> = Vec::new();
        while let Some(chunk) = resp
            .chunk()
            .await
            .map_err(|e| format!("body read error: {}", e))?
        {
            if buf.len() + chunk.len() > MAX_RESPONSE_BYTES {
                return Err("response too large".to_string());
            }
            buf.extend_from_slice(&chunk);
        }
        parse_select_response(&buf)
    }

    /// Returns the relay address to use: the manager's validated choice, or `official`.
    async fn select(
        &self,
        official: String,
        pa: IpAddr,
        pb: IpAddr,
        trusted: &[String],
        local_ip: &str,
    ) -> String {
        if !self.cfg.enabled || self.cfg.client.is_none() {
            self.stats.fallback_disabled.fetch_add(1, Ordering::Relaxed);
            return official;
        }
        self.stats.requests.fetch_add(1, Ordering::Relaxed);
        if self.breaker.is_open() {
            self.stats.fallback_circuit.fetch_add(1, Ordering::Relaxed);
            if self.throttle.allow(TH_CIRCUIT) {
                warn!(
                    "rrm hook: circuit open, using official relay selection [{}]",
                    self.stats_line()
                );
            }
            return official;
        }
        let _permit = match self.sem.try_acquire() {
            Ok(p) => p,
            Err(_) => {
                self.stats.fallback_busy.fetch_add(1, Ordering::Relaxed);
                if self.throttle.allow(TH_BUSY) {
                    warn!(
                        "rrm hook: concurrency limit ({} in-flight) reached, using official relay selection [{}]",
                        self.cfg.max_inflight,
                        self.stats_line()
                    );
                }
                return official;
            }
        };
        let outcome = tokio::time::timeout(self.cfg.timeout, self.call_manager(pa, pb)).await;
        drop(_permit);
        match outcome {
            Ok(Ok(Some(relay))) => {
                if is_trusted(&relay, trusted, local_ip) {
                    self.breaker.on_success();
                    self.stats.ok.fetch_add(1, Ordering::Relaxed);
                    debug!(
                        "rrm hook: manager selected relay {} for {} <-> {}",
                        relay, pa, pb
                    );
                    relay
                } else {
                    self.record_failure(TH_INVALID, "manager returned a relay outside the trusted list", &relay);
                    official
                }
            }
            Ok(Ok(None)) => {
                // A well-formed fallback decision is not a hook failure: keep the circuit closed.
                self.breaker.on_success();
                self.stats.fallback_manager.fetch_add(1, Ordering::Relaxed);
                if self.throttle.allow(TH_MANAGER) {
                    warn!(
                        "rrm hook: manager reported fallback (no available node), using official relay selection [{}]",
                        self.stats_line()
                    );
                }
                official
            }
            Ok(Err(err)) => {
                self.record_failure(TH_ERROR, "manager request failed", &err);
                official
            }
            Err(_) => {
                self.record_failure(
                    TH_TIMEOUT,
                    "manager request timed out",
                    &format!("{} ms", self.cfg.timeout.as_millis()),
                );
                official
            }
        }
    }
}

static HOOK: OnceLock<Hook> = OnceLock::new();

/// Entry point called from the official hbbs relay selection call sites.
///
/// * `official`  – the official `get_relay_server(pa, pb)` result, always kept as fallback
/// * `pa`, `pb`  – the two peers' socket IP addresses as seen by hbbs (trusted transport layer)
/// * `trusted`   – the official admin-configured relay list (`relay_servers0`)
/// * `local_ip`  – the official LAN relay IP (`inner.local_ip`), allowed when non-empty
///
/// Never blocks the hbbs event loop tasks beyond the bounded timeout and never panics.
pub async fn select_relay(
    official: String,
    pa: IpAddr,
    pb: IpAddr,
    trusted: &[String],
    local_ip: &str,
) -> String {
    let hook = HOOK.get_or_init(Hook::from_env);
    hook.select(official, pa, pb, trusted, local_ip).await
}

/// Hook version string.
pub fn hook_version() -> &'static str {
    HOOK_VERSION
}

// ---------------------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use hbb_common::tokio::io::{AsyncReadExt, AsyncWriteExt};
    use hbb_common::tokio::net::TcpListener;
    use std::future::Future;
    use std::sync::Arc;

    fn block_on<F: Future>(f: F) -> F::Output {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(f)
    }

    fn trusted() -> Vec<String> {
        vec![
            "relay-a.example.com".to_string(),
            "relay-b.example.com:21117".to_string(),
            "10.0.0.5".to_string(),
        ]
    }

    fn test_hook(url: &str, timeout_ms: u64, max_inflight: usize, threshold: u32) -> Hook {
        test_hook_with_cooldown(url, timeout_ms, max_inflight, threshold, 5_000)
    }

    fn test_hook_with_cooldown(
        url: &str,
        timeout_ms: u64,
        max_inflight: usize,
        threshold: u32,
        cooldown_ms: u64,
    ) -> Hook {
        let cfg = HookConfig::build(
            true,
            url.to_string(),
            String::new(),
            timeout_ms,
            threshold,
            cooldown_ms,
            max_inflight,
        );
        assert!(cfg.client.is_some(), "test client must build");
        Hook::new(cfg)
    }

    /// Minimal HTTP/1.1 responder for one or more requests; `delay` is applied before
    /// answering, `body` is the JSON response body.
    async fn spawn_http_server(
        body: &'static str,
        delay: Duration,
        status_line: &'static str,
    ) -> std::net::SocketAddr {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            loop {
                let (mut sock, _) = match listener.accept().await {
                    Ok(x) => x,
                    Err(_) => return,
                };
                tokio::spawn(async move {
                    let mut buf = [0u8; 4096];
                    // Read headers (and possibly body) — one read is enough for our tiny requests.
                    let _ = sock.read(&mut buf).await;
                    if !delay.is_zero() {
                        tokio::time::sleep(delay).await;
                    }
                    let resp = format!(
                        "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                        status_line,
                        body.len(),
                        body
                    );
                    let _ = sock.write_all(resp.as_bytes()).await;
                    let _ = sock.flush().await;
                });
            }
        });
        addr
    }

    #[test]
    fn normalize_relay_cases() {
        assert_eq!(normalize_relay("Relay-A.Example.com").unwrap(), "relay-a.example.com:21117");
        assert_eq!(normalize_relay("relay-a.example.com:21118").unwrap(), "relay-a.example.com:21118");
        assert_eq!(normalize_relay("10.0.0.5").unwrap(), "10.0.0.5:21117");
        assert_eq!(normalize_relay("[2001:DB8::1]").unwrap(), "[2001:db8::1]:21117");
        assert_eq!(normalize_relay("[2001:db8::1]:21117").unwrap(), "[2001:db8::1]:21117");
        for bad in [
            "", " http://x", "http://relay.example.com", "relay.example.com/path", "relay.example.com:0",
            "relay.example.com:70000", "relay.example.com:abc", "2001:db8::1", "[2001:db8::1", "host name",
            "-bad.example.com", "bad-.example.com", "a..b", "relay.example.com\n", "host:21117:1",
        ] {
            assert!(normalize_relay(bad).is_none(), "expected invalid: {:?}", bad);
        }
        assert!(normalize_relay(&"a".repeat(260)).is_none());
    }

    #[test]
    fn trusted_list_matching() {
        let t = trusted();
        assert!(is_trusted("relay-a.example.com", &t, ""));
        assert!(is_trusted("relay-b.example.com:21117", &t, ""));
        assert!(is_trusted("RELAY-B.example.com", &t, ""));
        assert!(is_trusted("10.0.0.5:21117", &t, ""));
        assert!(!is_trusted("evil.example.com:21117", &t, ""));
        assert!(!is_trusted("relay-a.example.com:21118", &t, ""));
        assert!(!is_trusted("", &t, ""));
        assert!(is_trusted("192.168.1.9", &t, "192.168.1.9"));
        assert!(!is_trusted("192.168.1.10", &t, "192.168.1.9"));
        assert!(!is_trusted("relay-a.example.com@evil.com", &t, ""));
    }

    #[test]
    fn parse_responses() {
        assert_eq!(
            parse_select_response(br#"{"api_version":"1","status":"ok","node_id":"sg-01","relay":"relay-a.example.com:21117","reason":"regional_priority"}"#).unwrap(),
            Some("relay-a.example.com:21117".to_string())
        );
        assert_eq!(
            parse_select_response(br#"{"api_version":"1","status":"fallback","reason":"no_available_node"}"#).unwrap(),
            None
        );
        assert_eq!(
            parse_select_response(br#"{"api_version":1,"status":"ok","relay":"r.example.com"}"#).unwrap(),
            Some("r.example.com".to_string())
        );
        assert!(parse_select_response(br#"{"api_version":"2","status":"ok","relay":"r"}"#).is_err());
        assert!(parse_select_response(br#"{"status":"ok","relay":"r"}"#).is_err());
        assert!(parse_select_response(br#"{"api_version":"1","status":"ok"}"#).is_err());
        assert!(parse_select_response(br#"{"api_version":"1","status":"weird"}"#).is_err());
        assert!(parse_select_response(b"not json").is_err());
        assert!(parse_select_response(b"").is_err());
    }

    #[test]
    fn breaker_opens_and_recovers() {
        let b = Breaker::new();
        assert!(!b.is_open());
        assert!(!b.on_failure(3, Duration::from_millis(100)));
        assert!(!b.on_failure(3, Duration::from_millis(100)));
        assert!(b.on_failure(3, Duration::from_millis(100)));
        assert!(b.is_open());
        std::thread::sleep(Duration::from_millis(120));
        assert!(!b.is_open());
        b.on_success();
        assert_eq!(b.consecutive_failures.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn selects_trusted_relay_from_manager() {
        block_on(async {
            let addr = spawn_http_server(
                r#"{"api_version":"1","status":"ok","node_id":"b","relay":"relay-b.example.com:21117","reason":"regional_priority"}"#,
                Duration::ZERO,
                "200 OK",
            )
            .await;
            let hook = test_hook(&format!("http://{}", addr), 200, 8, 3);
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "relay-b.example.com:21117");
            assert_eq!(hook.stats.ok.load(Ordering::Relaxed), 1);
            assert_eq!(hook.breaker.consecutive_failures.load(Ordering::Relaxed), 0);
        });
    }

    #[test]
    fn rejects_untrusted_relay() {
        block_on(async {
            let addr = spawn_http_server(
                r#"{"api_version":"1","status":"ok","relay":"evil.example.com:21117"}"#,
                Duration::ZERO,
                "200 OK",
            )
            .await;
            let hook = test_hook(&format!("http://{}", addr), 200, 8, 3);
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "official.example:21117");
            assert_eq!(hook.stats.fallback_invalid.load(Ordering::Relaxed), 1);
            assert_eq!(hook.breaker.consecutive_failures.load(Ordering::Relaxed), 1);
        });
    }

    #[test]
    fn fallback_status_keeps_circuit_closed() {
        block_on(async {
            let addr = spawn_http_server(
                r#"{"api_version":"1","status":"fallback","reason":"no_available_node"}"#,
                Duration::ZERO,
                "200 OK",
            )
            .await;
            let hook = test_hook(&format!("http://{}", addr), 200, 8, 2);
            for _ in 0..3 {
                let out = hook
                    .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                    .await;
                assert_eq!(out, "official.example:21117");
            }
            assert_eq!(hook.stats.fallback_manager.load(Ordering::Relaxed), 3);
            assert_eq!(hook.breaker.consecutive_failures.load(Ordering::Relaxed), 0);
            assert!(!hook.breaker.is_open());
        });
    }

    #[test]
    fn timeout_falls_back_fast_and_opens_circuit() {
        block_on(async {
            let addr = spawn_http_server(
                r#"{"api_version":"1","status":"ok","relay":"relay-a.example.com:21117"}"#,
                Duration::from_millis(600),
                "200 OK",
            )
            .await;
            // Long cooldown so the third call deterministically observes the open circuit even
            // when the test host is heavily loaded.
            let hook = Arc::new(test_hook_with_cooldown(&format!("http://{}", addr), 30, 8, 2, 10_000));
            let start = Instant::now();
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "official.example:21117");
            assert!(start.elapsed() < Duration::from_millis(250), "timeout did not bound wait: {:?}", start.elapsed());
            assert_eq!(hook.stats.fallback_timeout.load(Ordering::Relaxed), 1);

            let _ = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert!(hook.breaker.is_open(), "circuit should open after threshold failures");
            // Third call must short-circuit without any network wait.
            let t0 = Instant::now();
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "official.example:21117");
            assert!(t0.elapsed() < Duration::from_millis(50));
            assert_eq!(hook.stats.fallback_circuit.load(Ordering::Relaxed), 1);
        });
    }

    #[test]
    fn connection_refused_falls_back() {
        block_on(async {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            let addr = listener.local_addr().unwrap();
            drop(listener);
            let hook = test_hook(&format!("http://{}", addr), 200, 8, 5);
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "official.example:21117");
            assert_eq!(hook.stats.fallback_error.load(Ordering::Relaxed), 1);
        });
    }

    #[test]
    fn concurrency_limit_falls_back_immediately() {
        block_on(async {
            let addr = spawn_http_server(
                r#"{"api_version":"1","status":"ok","relay":"relay-a.example.com:21117"}"#,
                Duration::from_millis(80),
                "200 OK",
            )
            .await;
            let hook = Arc::new(test_hook(&format!("http://{}", addr), 500, 1, 5));
            let h1 = hook.clone();
            let first = tokio::spawn(async move {
                h1.select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "").await
            });
            tokio::time::sleep(Duration::from_millis(15)).await;
            let t0 = Instant::now();
            let second = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(second, "official.example:21117");
            assert!(t0.elapsed() < Duration::from_millis(30), "busy fallback should not queue");
            assert_eq!(hook.stats.fallback_busy.load(Ordering::Relaxed), 1);
            let first_out = first.await.unwrap();
            assert_eq!(first_out, "relay-a.example.com:21117");
        });
    }

    #[test]
    fn disabled_hook_returns_official() {
        block_on(async {
            let hook = Hook::new(HookConfig::build(false, DEFAULT_ENDPOINT.to_string(), String::new(), 30, 3, 100, 4));
            let out = hook
                .select("official.example:21117".into(), "192.0.2.1".parse().unwrap(), "198.51.100.2".parse().unwrap(), &trusted(), "")
                .await;
            assert_eq!(out, "official.example:21117");
            assert_eq!(hook.stats.fallback_disabled.load(Ordering::Relaxed), 1);
        });
    }
}
