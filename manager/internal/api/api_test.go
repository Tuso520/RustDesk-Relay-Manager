package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/app"
	"github.com/rustdesk-relay-manager/manager/internal/auth"
	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/node"
	"github.com/rustdesk-relay-manager/manager/internal/version"
	"github.com/rustdesk-relay-manager/manager/internal/web"
)

const testAdminPassword = "test-admin-password-1"

type testEnv struct {
	t       *testing.T
	srv     *httptest.Server
	app     *app.App
	store   *config.Store
	client  *http.Client
	csrf    string
	dir     string
	relays  []net.Listener
	hookTok string
}

func startRelayListener(t *testing.T) (string, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String(), ln
}

func newTestEnv(t *testing.T, hookToken string, mutate func(*config.Config)) *testEnv {
	t.Helper()
	for _, k := range []string{"RRM_ADMIN_PASSWORD", "RRM_HOOK_TOKEN", "RRM_GEOIP_LICENSE_KEY", "RRM_VERSIONS_FILE"} {
		t.Setenv(k, "")
	}
	if hookToken != "" {
		t.Setenv("RRM_HOOK_TOKEN", hookToken)
	}
	dir := t.TempDir()
	addrA, lnA := startRelayListener(t)
	addrB, lnB := startRelayListener(t)

	hash, err := auth.HashPassword(testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server = config.ServerConfig{Enabled: true, Listen: "127.0.0.1:18080", LogLevel: "info"}
	cfg.Admin = config.AdminConfig{PasswordHash: hash, SessionTTLMinutes: 60}
	cfg.Health = config.HealthConfig{
		IntervalSeconds: 1, TimeoutMs: 300, FailureThreshold: 2, RecoveryThreshold: 1,
		DegradedAfterFailures: 1, DegradedLatencyMs: 500, MaxConcurrency: 4,
	}
	cfg.GeoIP = config.GeoIPConfig{
		Database: dir + "/missing.mmdb", AutoUpdate: false, CacheTTLSeconds: 60, CacheSize: 64,
		UpdateIntervalHours: 24, UpdateTimeoutSeconds: 10,
		Overrides: []config.GeoOverride{{CIDR: "127.0.0.0/8", Country: "TH"}},
	}
	cfg.Scheduler = config.SchedulerConfig{
		Strategy: "geo_weighted", DefaultNode: "sg-01",
		Weights:            config.Weights{Geography: 70, Health: 20, NodeWeight: 10},
		DefaultRegionCost:  50,
		SameCountryCost:    5,
		SameRegionCost:     25,
		UnknownCountryCost: 50,
	}
	cfg.Nodes = []node.Node{
		{ID: "sg-01", Name: "新加坡中继", Address: addrA, Country: "SG", Region: "AS", Enabled: true, Weight: 100, Priority: 10},
		{ID: "my-01", Name: "马来西亚中继", Address: addrB, Country: "MY", Region: "AS", Enabled: true, Weight: 100, Priority: 10},
	}
	cfg.RegionalCost = map[string]map[string]int{
		"TH": {"sg-01": 10, "my-01": 20},
		"MY": {"sg-01": 15, "my-01": 5},
		"SG": {"sg-01": 5, "my-01": 15},
	}
	cfg.Logging = config.LoggingConfig{File: "none", RetentionDays: 1, MaxTotalSizeMB: 5, MaxFileSizeMB: 1, AnonymizeIP: true, MemoryEntries: 200}
	if mutate != nil {
		mutate(cfg)
	}
	cfg.Normalize()
	data, err := config.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := dir + "/config.yaml"
	if err := config.WriteFileAtomic(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load test config: %v", err)
	}
	logger := logging.New(logging.Options{Level: "debug", MemoryEntries: 200, Stdout: io.Discard, DisablePeriodicPrune: true})
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, store, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		a.Stop()
	})
	srv := httptest.NewServer(New(a, web.FS()).Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	e := &testEnv{
		t: t, srv: srv, app: a, store: store, dir: dir,
		client: &http.Client{Jar: jar, Timeout: 5 * time.Second},
		relays: []net.Listener{lnA, lnB}, hookTok: hookToken,
	}
	// Wait for the health checker to mark both relay listeners online.
	deadline := time.Now().Add(4 * time.Second)
	for {
		views := a.NodeViews()
		online := 0
		for _, v := range views {
			if v.Status == "online" {
				online++
			}
		}
		if online == len(views) && len(views) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("nodes did not become online: %+v", views)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return e
}

func (e *testEnv) do(method, path string, body any, headers map[string]string) (*http.Response, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp, out
}

func (e *testEnv) login() {
	e.t.Helper()
	resp, out := e.do("POST", "/api/v1/auth/login", map[string]string{"password": testAdminPassword}, nil)
	if resp.StatusCode != 200 {
		e.t.Fatalf("login failed: %d %v", resp.StatusCode, out)
	}
	e.csrf, _ = out["csrf_token"].(string)
	if e.csrf == "" {
		e.t.Fatalf("no csrf token in login response")
	}
}

func (e *testEnv) admin(method, path string, body any) (*http.Response, map[string]any) {
	e.t.Helper()
	return e.do(method, path, body, map[string]string{csrfHeaderName: e.csrf})
}

func TestHealthEndpointsAndSecurityHeaders(t *testing.T) {
	e := newTestEnv(t, "", nil)
	resp, body := e.do("GET", "/healthz", nil, nil)
	if resp.StatusCode != 200 || body["status"] != "ok" {
		t.Fatalf("healthz: %d %v", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("security headers missing: %v", resp.Header)
	}
	resp, body = e.do("GET", "/readyz", nil, nil)
	if resp.StatusCode != 200 || body["status"] != "ready" {
		t.Fatalf("readyz: %d %v", resp.StatusCode, body)
	}
	// Static UI is served from the embedded FS.
	resp, _ = e.do("GET", "/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("index: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp, _ = e.do("GET", "/app.js", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("app.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp, body = e.do("GET", "/api/v1/does-not-exist", nil, nil)
	if resp.StatusCode != 404 || body["error"] == nil {
		t.Fatalf("unknown api: %d %v", resp.StatusCode, body)
	}
	// Public endpoints must not leak node data.
	resp, body = e.do("GET", "/api/v1/status", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("status without login: %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("api cache-control missing")
	}
	// Method not allowed.
	resp, _ = e.do("GET", "/api/v1/relay/select", nil, nil)
	if resp.StatusCode != 405 {
		t.Fatalf("GET select should be 405, got %d", resp.StatusCode)
	}
}

func TestLoginSessionCSRFAndLogout(t *testing.T) {
	e := newTestEnv(t, "", nil)
	// Wrong password.
	resp, body := e.do("POST", "/api/v1/auth/login", map[string]string{"password": "wrong-password-xx"}, nil)
	if resp.StatusCode != 401 || !strings.Contains(body["error"].(map[string]any)["code"].(string), "invalid_credentials") {
		t.Fatalf("wrong password: %d %v", resp.StatusCode, body)
	}
	// Unknown fields rejected.
	resp, _ = e.do("POST", "/api/v1/auth/login", map[string]string{"password": "x", "role": "superadmin"}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("unknown field should be rejected, got %d", resp.StatusCode)
	}
	e.login()
	resp, body = e.do("GET", "/api/v1/auth/me", nil, nil)
	if resp.StatusCode != 200 || body["csrf_token"] != e.csrf || body["authenticated"] != true {
		t.Fatalf("me: %d %v", resp.StatusCode, body)
	}
	// Mutation without CSRF token -> 403.
	resp, body = e.do("PUT", "/api/v1/nodes/sg-01", map[string]any{"weight": 50}, nil)
	if resp.StatusCode != 403 || body["error"].(map[string]any)["code"] != "invalid_csrf" {
		t.Fatalf("missing csrf: %d %v", resp.StatusCode, body)
	}
	// Wrong CSRF -> 403.
	resp, _ = e.do("PUT", "/api/v1/nodes/sg-01", map[string]any{"weight": 50}, map[string]string{csrfHeaderName: "deadbeef"})
	if resp.StatusCode != 403 {
		t.Fatalf("bad csrf: %d", resp.StatusCode)
	}
	// Cross-origin mutation rejected even with valid CSRF.
	resp, _ = e.do("PUT", "/api/v1/nodes/sg-01", map[string]any{"weight": 50}, map[string]string{csrfHeaderName: e.csrf, "Origin": "https://evil.example"})
	if resp.StatusCode != 403 {
		t.Fatalf("cross-origin should be rejected: %d", resp.StatusCode)
	}
	// Valid mutation.
	resp, body = e.admin("PUT", "/api/v1/nodes/sg-01", map[string]any{"weight": 55})
	if resp.StatusCode != 200 {
		t.Fatalf("update node: %d %v", resp.StatusCode, body)
	}
	// Session cookie attributes (fresh client so the main session's cookie/csrf stay intact).
	fresh := &http.Client{Timeout: 5 * time.Second}
	loginBody, _ := json.Marshal(map[string]string{"password": testAdminPassword})
	u, err := fresh.Post(e.srv.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	u.Body.Close()
	found := false
	for _, c := range u.Cookies() {
		if c.Name == sessionCookieName {
			found = true
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
				t.Fatalf("cookie flags weak: %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("session cookie not set")
	}
	// Logout invalidates the session.
	resp, _ = e.admin("POST", "/api/v1/auth/logout", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	resp, _ = e.do("GET", "/api/v1/status", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("after logout expected 401, got %d", resp.StatusCode)
	}
}

func TestLoginRateLimitHTTP(t *testing.T) {
	e := newTestEnv(t, "", nil)
	for i := 0; i < 5; i++ {
		resp, _ := e.do("POST", "/api/v1/auth/login", map[string]string{"password": "wrong-password-xx"}, nil)
		if resp.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	resp, body := e.do("POST", "/api/v1/auth/login", map[string]string{"password": testAdminPassword}, nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 lockout, got %d %v", resp.StatusCode, body)
	}
}

func TestSelectEndpoint(t *testing.T) {
	e := newTestEnv(t, "hook-secret", nil)
	e.login()
	url := "/api/v1/relay/select"
	valid := map[string]string{"source_ip": "192.0.2.10", "target_ip": "198.51.100.20", "request_id": "opaque-request-id"}

	// Token required.
	resp, body := e.do("POST", url, valid, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("missing token: %d %v", resp.StatusCode, body)
	}
	resp, _ = e.do("POST", url, valid, map[string]string{hookTokenHeader: "wrong"})
	if resp.StatusCode != 401 {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	// Valid request (private test IPs are non-public -> unknown -> default node). With override 127/8 -> TH
	// both sides resolve TH: matrix TH sg=10 my=20 -> sg-01 deterministic.
	resp, body = e.do("POST", url, map[string]string{"source_ip": "127.0.0.1", "target_ip": "127.0.0.1", "request_id": "r1"}, map[string]string{hookTokenHeader: "hook-secret"})
	if resp.StatusCode != 200 || body["status"] != "ok" || body["node_id"] != "sg-01" || body["relay"] == "" || body["api_version"] != version.APIVersion {
		t.Fatalf("select ok: %d %v", resp.StatusCode, body)
	}
	if body["relay"] != e.app.NodeViews()[0].Address {
		t.Fatalf("relay mismatch: %v vs %v", body["relay"], e.app.NodeViews()[0].Address)
	}
	// Bearer token also accepted.
	resp, body = e.do("POST", url, valid, map[string]string{"Authorization": "Bearer hook-secret"})
	if resp.StatusCode != 200 || body["status"] != "ok" {
		t.Fatalf("bearer token: %d %v", resp.StatusCode, body)
	}
	// Malformed JSON -> well-formed fallback.
	resp, body = e.do("POST", url, "{not json", map[string]string{hookTokenHeader: "hook-secret"})
	if resp.StatusCode != 400 || body["status"] != "fallback" || body["reason"] != "bad_request" {
		t.Fatalf("bad json: %d %v", resp.StatusCode, body)
	}
	// Invalid IP -> fallback invalid_ip.
	resp, body = e.do("POST", url, map[string]string{"source_ip": "999.1.1.1", "target_ip": "1.2.3.4"}, map[string]string{hookTokenHeader: "hook-secret"})
	if resp.StatusCode != 400 || body["status"] != "fallback" || body["reason"] != "invalid_ip" {
		t.Fatalf("invalid ip: %d %v", resp.StatusCode, body)
	}
	// Oversized body rejected.
	big := `{"source_ip":"1.2.3.4","target_ip":"5.6.7.8","request_id":"` + strings.Repeat("a", 5000) + `"}`
	resp, body = e.do("POST", url, big, map[string]string{hookTokenHeader: "hook-secret"})
	if resp.StatusCode != 400 || body["status"] != "fallback" || body["reason"] != "bad_request" {
		t.Fatalf("oversized: %d %v", resp.StatusCode, body)
	}
	// No available node -> 200 with fallback reason.
	e.admin("PUT", "/api/v1/nodes/sg-01", map[string]any{"enabled": false})
	e.admin("PUT", "/api/v1/nodes/my-01", map[string]any{"enabled": false})
	resp, body = e.do("POST", url, valid, map[string]string{hookTokenHeader: "hook-secret"})
	if resp.StatusCode != 200 || body["status"] != "fallback" || body["reason"] != "no_available_node" {
		t.Fatalf("no nodes: %d %v", resp.StatusCode, body)
	}
	// Stats recorded.
	st, _ := e.admin("GET", "/api/v1/status", nil)
	_ = st
	status := e.app.Status()
	if status.Select.Total != 3 || status.Select.OK != 2 || status.Select.Fallback != 1 {
		t.Fatalf("select stats not recorded: %+v", status.Select)
	}
}

func TestSelectRejectsNonLoopbackWithoutAllowlist(t *testing.T) {
	e := newTestEnv(t, "", nil)
	// Simulate a non-loopback remote address with the handler directly.
	req := httptest.NewRequest("POST", "/api/v1/relay/select", strings.NewReader(`{"source_ip":"1.2.3.4","target_ip":"5.6.7.8"}`))
	req.RemoteAddr = "203.0.113.50:4444"
	rec := httptest.NewRecorder()
	New(e.app, web.FS()).Handler().ServeHTTP(rec, req)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "forbidden_source") {
		t.Fatalf("non-loopback select must be rejected: %d %s", rec.Code, rec.Body.String())
	}
	// With allowed_sources covering the source, the request is accepted.
	e2 := newTestEnv(t, "", func(c *config.Config) {
		c.Server.AllowedSources = []string{"203.0.113.0/24"}
	})
	req2 := httptest.NewRequest("POST", "/api/v1/relay/select", strings.NewReader(`{"source_ip":"1.2.3.4","target_ip":"5.6.7.8"}`))
	req2.RemoteAddr = "203.0.113.50:4444"
	rec2 := httptest.NewRecorder()
	New(e2.app, web.FS()).Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), `"status":"ok"`) {
		t.Fatalf("allowed source should be accepted: %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestNodesCRUD(t *testing.T) {
	e := newTestEnv(t, "", nil)
	e.login()
	// List.
	resp, body := e.admin("GET", "/api/v1/nodes", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("list: %d", resp.StatusCode)
	}
	nodes := body["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	first := nodes[0].(map[string]any)
	if first["status"] != "online" || first["default"] != true || first["port"].(float64) <= 0 || first["selected_count"] == nil {
		t.Fatalf("node view fields missing: %v", first)
	}
	// Create.
	relayAddr, _ := startRelayListener(t)
	resp, body = e.admin("POST", "/api/v1/nodes", map[string]any{
		"id": "jp-01", "name": "日本中继", "address": relayAddr, "country": "jp", "weight": 80, "priority": 5, "backup": true,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, body)
	}
	created := body["node"].(map[string]any)
	if created["country"] != "JP" || created["enabled"] != true || created["weight"].(float64) != 80 || created["backup"] != true {
		t.Fatalf("created node: %v", created)
	}
	// Duplicate ID rejected.
	resp, body = e.admin("POST", "/api/v1/nodes", map[string]any{"id": "jp-01", "name": "dup", "address": relayAddr})
	if resp.StatusCode != 400 || !strings.Contains(body["error"].(map[string]any)["message"].(string), "already exists") {
		t.Fatalf("duplicate: %d %v", resp.StatusCode, body)
	}
	// Invalid address rejected with no config change.
	revBefore := e.store.Revision()
	resp, _ = e.admin("POST", "/api/v1/nodes", map[string]any{"id": "bad-01", "name": "bad", "address": "http://evil.example"})
	if resp.StatusCode != 400 || e.store.Revision() != revBefore {
		t.Fatalf("invalid node accepted: %d", resp.StatusCode)
	}
	// Missing required fields.
	resp, _ = e.admin("POST", "/api/v1/nodes", map[string]any{"name": "no id", "address": relayAddr})
	if resp.StatusCode != 400 {
		t.Fatalf("missing id: %d", resp.StatusCode)
	}
	// Update: default + weight (port stays unchanged when omitted).
	resp, body = e.admin("PUT", "/api/v1/nodes/jp-01", map[string]any{"default": true, "weight": 33})
	if resp.StatusCode != 200 {
		t.Fatalf("update: %d %v", resp.StatusCode, body)
	}
	updated := body["node"].(map[string]any)
	if updated["default"] != true || updated["weight"].(float64) != 33 || updated["address"] != relayAddr {
		t.Fatalf("update result: %v", updated)
	}
	// Port override rewrites just the port of the existing address.
	port := updated["port"].(float64)
	resp, body = e.admin("PUT", "/api/v1/nodes/jp-01", map[string]any{"port": int(port)})
	if resp.StatusCode != 200 || body["node"].(map[string]any)["address"] != relayAddr {
		t.Fatalf("port update same port: %d %v", resp.StatusCode, body)
	}
	// ID change rejected.
	resp, _ = e.admin("PUT", "/api/v1/nodes/jp-01", map[string]any{"id": "other"})
	if resp.StatusCode != 400 {
		t.Fatalf("id change: %d", resp.StatusCode)
	}
	// Manual check.
	resp, body = e.admin("POST", "/api/v1/nodes/jp-01/check", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("check: %d %v", resp.StatusCode, body)
	}
	if st := body["node"].(map[string]any)["status"]; st != "online" && st != "unknown" {
		// The node was probed synchronously; it must be online (listener accepts) and never offline.
		t.Fatalf("manual check status: %v", body["node"])
	}
	resp, _ = e.admin("POST", "/api/v1/nodes/ghost/check", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("check missing node: %d", resp.StatusCode)
	}
	// Add matrix + rule entries referencing jp-01, then delete and verify pruning.
	resp, body = e.admin("GET", "/api/v1/config", nil)
	cfgObj := body["config"].(map[string]any)
	rc := cfgObj["regional_cost"].(map[string]any)
	rc["TH"].(map[string]any)["jp-01"] = 30
	cfgObj["scheduler"].(map[string]any)["rules"] = []any{map[string]any{"name": "r-jp", "node_id": "jp-01", "mode": "force"}}
	resp, body = e.admin("PUT", "/api/v1/config", map[string]any{"config": cfgObj, "revision": body["revision"]})
	if resp.StatusCode != 200 {
		t.Fatalf("config put with jp references: %d %v", resp.StatusCode, body)
	}
	resp, body = e.admin("DELETE", "/api/v1/nodes/jp-01", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete: %d %v", resp.StatusCode, body)
	}
	cur := e.store.Current()
	if len(cur.Nodes) != 2 || cur.Scheduler.DefaultNode != "" || len(cur.Scheduler.Rules) != 0 {
		t.Fatalf("delete did not clean references: %+v", cur.Scheduler)
	}
	if _, exists := cur.RegionalCost["TH"]["jp-01"]; exists {
		t.Fatalf("matrix column not pruned")
	}
	// Deleting a missing node -> 404.
	resp, _ = e.admin("DELETE", "/api/v1/nodes/jp-01", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("delete missing: %d", resp.StatusCode)
	}
}

func TestConfigAPI(t *testing.T) {
	e := newTestEnv(t, "", nil)
	e.login()
	resp, body := e.admin("GET", "/api/v1/config", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("get config: %d", resp.StatusCode)
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "password_hash") || strings.Contains(string(raw), "$2a$") {
		t.Fatalf("config API leaked password hash")
	}
	rev := body["revision"].(string)
	cfgObj := body["config"].(map[string]any)
	cfgObj["server"].(map[string]any)["log_level"] = "debug"
	cfgObj["scheduler"].(map[string]any)["weights"] = map[string]any{"geography": 50, "health": 30, "node_weight": 20}
	// Stale revision -> 409.
	resp, body = e.admin("PUT", "/api/v1/config", map[string]any{"config": cfgObj, "revision": "stale-revision"})
	if resp.StatusCode != 409 {
		t.Fatalf("stale revision want 409: %d %v", resp.StatusCode, body)
	}
	// Valid update.
	resp, body = e.admin("PUT", "/api/v1/config", map[string]any{"config": cfgObj, "revision": rev})
	if resp.StatusCode != 200 || body["revision"] == rev {
		t.Fatalf("config put: %d %v", resp.StatusCode, body)
	}
	newRev := body["revision"].(string)
	cur := e.store.Current()
	if cur.Server.LogLevel != "debug" || cur.Scheduler.Weights.Geography != 50 || cur.Admin.PasswordHash == "" {
		t.Fatalf("config not applied or admin hash lost: %+v", cur.Admin)
	}
	// Admin section in payload is ignored (hash preserved).
	cfgObj["admin"] = map[string]any{"password_hash": "$2a$11$attacker" + strings.Repeat("x", 44), "session_ttl_minutes": 10}
	resp, body = e.admin("PUT", "/api/v1/config", map[string]any{"config": cfgObj, "revision": newRev})
	if resp.StatusCode != 200 {
		t.Fatalf("config put 2: %d %v", resp.StatusCode, body)
	}
	if !auth.CheckPassword(e.store.Current().Admin.PasswordHash, testAdminPassword) {
		t.Fatal("admin password hash was overwritten via config API")
	}
	// Invalid config rejected, current config unchanged.
	rev2 := body["revision"].(string)
	cfgObj["scheduler"].(map[string]any)["weights"] = map[string]any{"geography": -1, "health": 0, "node_weight": 0}
	resp, body = e.admin("PUT", "/api/v1/config", map[string]any{"config": cfgObj, "revision": rev2})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid config want 400: %d %v", resp.StatusCode, body)
	}
	if e.store.Revision() != rev2 || e.store.Current().Scheduler.Weights.Geography != 50 {
		t.Fatal("invalid config changed state")
	}
	// Export YAML is sanitized.
	resp, _ = e.admin("GET", "/api/v1/config/export", nil)
	// do() parsed body as JSON (nil); fetch raw again.
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/config/export", nil)
	expResp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	expData, _ := io.ReadAll(expResp.Body)
	expResp.Body.Close()
	if expResp.StatusCode != 200 || !strings.Contains(string(expData), "version: 1") || strings.Contains(string(expData), "password_hash") || strings.Contains(string(expData), "$2a$") {
		t.Fatalf("export invalid: %d %s", expResp.StatusCode, expData)
	}
	// Import modified YAML.
	imported := strings.Replace(string(expData), "geography: 50", "geography: 60", 1)
	resp, body = e.admin("POST", "/api/v1/config/import", imported)
	if resp.StatusCode != 200 || e.store.Current().Scheduler.Weights.Geography != 60 {
		t.Fatalf("import: %d %v geo=%d", resp.StatusCode, body, e.store.Current().Scheduler.Weights.Geography)
	}
	if !auth.CheckPassword(e.store.Current().Admin.PasswordHash, testAdminPassword) {
		t.Fatal("import dropped admin hash")
	}
	// Import invalid YAML rejected.
	resp, _ = e.admin("POST", "/api/v1/config/import", "version: 1\nnodes: [broken")
	if resp.StatusCode != 400 {
		t.Fatalf("invalid import: %d", resp.StatusCode)
	}
}

func TestSchedulerTestEndpoint(t *testing.T) {
	e := newTestEnv(t, "", nil)
	e.login()
	resp, body := e.admin("POST", "/api/v1/scheduler/test", map[string]any{"source_country": "TH", "target_country": "VN"})
	if resp.StatusCode != 200 || body["status"] != "ok" || body["node_id"] != "sg-01" || body["reason"] != "regional_priority" {
		t.Fatalf("simulate TH->VN: %d %v", resp.StatusCode, body)
	}
	scores := body["scores"].([]any)
	if len(scores) != 2 {
		t.Fatalf("scores count: %d", len(scores))
	}
	first := scores[0].(map[string]any)
	for _, k := range []string{"node_id", "eligible", "source_cost", "target_cost", "geo_cost", "health_cost", "config_cost", "total"} {
		if _, ok := first[k]; !ok {
			t.Fatalf("score missing %s: %v", k, first)
		}
	}
	if body["source"].(map[string]any)["lookup_source"] != "input" {
		t.Fatalf("source lookup: %v", body["source"])
	}
	// IP mode uses GeoIP overrides (127/8 -> TH).
	resp, body = e.admin("POST", "/api/v1/scheduler/test", map[string]any{"source_ip": "127.0.0.1", "target_ip": "127.0.0.2"})
	if resp.StatusCode != 200 || body["source"].(map[string]any)["country"] != "TH" || body["source"].(map[string]any)["lookup_source"] != "override" {
		t.Fatalf("simulate by ip: %d %v", resp.StatusCode, body)
	}
	// Simulation must not change production statistics.
	if e.app.Status().Select.Total != 0 {
		t.Fatalf("simulation polluted stats: %+v", e.app.Status().Select)
	}
	// Invalid inputs.
	resp, _ = e.admin("POST", "/api/v1/scheduler/test", map[string]any{"source_country": "THA", "target_country": "VN"})
	if resp.StatusCode != 400 {
		t.Fatalf("bad country: %d", resp.StatusCode)
	}
	resp, _ = e.admin("POST", "/api/v1/scheduler/test", map[string]any{"source_country": "TH"})
	if resp.StatusCode != 400 {
		t.Fatalf("missing target: %d", resp.StatusCode)
	}
}

func TestLogsVersionGeoIPEndpoints(t *testing.T) {
	e := newTestEnv(t, "", nil)
	e.login()
	resp, body := e.admin("GET", "/api/v1/logs?limit=20", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("logs: %d", resp.StatusCode)
	}
	entries := body["entries"].([]any)
	if len(entries) == 0 {
		t.Fatal("expected startup log entries in ring")
	}
	entry := entries[0].(map[string]any)
	for _, k := range []string{"time", "level", "message"} {
		if _, ok := entry[k]; !ok {
			t.Fatalf("log entry missing %s: %v", k, entry)
		}
	}
	resp, _ = e.admin("GET", "/api/v1/logs?level=warn&component=health&limit=5", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("filtered logs: %d", resp.StatusCode)
	}
	resp, _ = e.admin("GET", "/api/v1/logs?limit=9999", nil)
	if resp.StatusCode != 400 {
		t.Fatalf("limit bound: %d", resp.StatusCode)
	}
	resp, _ = e.admin("GET", "/api/v1/logs?component=BAD%21", nil)
	if resp.StatusCode != 400 {
		t.Fatalf("component validation: %d", resp.StatusCode)
	}
	// Version endpoint.
	resp, body = e.admin("GET", "/api/v1/version", nil)
	if resp.StatusCode != 200 || body["manager"].(map[string]any)["version"] != version.Version || body["compatibility_status"] != "unknown" {
		t.Fatalf("version: %d %v", resp.StatusCode, body)
	}
	// GeoIP status and manual update failure (no URL/key configured).
	resp, body = e.admin("GET", "/api/v1/geoip", nil)
	if resp.StatusCode != 200 || body["available"] != false || body["path"] == "" {
		t.Fatalf("geoip status: %d %v", resp.StatusCode, body)
	}
	resp, body = e.admin("POST", "/api/v1/geoip/update", nil)
	if resp.StatusCode != 502 || body["error"].(map[string]any)["code"] != "geoip_update_failed" {
		t.Fatalf("geoip update failure: %d %v", resp.StatusCode, body)
	}
	// Status endpoint aggregates.
	resp, body = e.admin("GET", "/api/v1/status", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	nodes := body["nodes"].(map[string]any)
	if nodes["total"].(float64) != 2 || nodes["online"].(float64) != 2 || nodes["default_node"] != "sg-01" {
		t.Fatalf("status nodes: %v", nodes)
	}
	geo := body["geoip"].(map[string]any)
	if geo["available"] != false {
		t.Fatalf("status geoip: %v", geo)
	}
	if body["logging"].(map[string]any)["dropped_writes"].(float64) != 0 {
		t.Fatalf("logging stats: %v", body["logging"])
	}
}

func TestPasswordChangeEndpoint(t *testing.T) {
	e := newTestEnv(t, "", nil)
	e.login()
	// Wrong current password.
	resp, body := e.admin("POST", "/api/v1/auth/password", map[string]string{"current_password": "wrong-password-1", "new_password": "new-password-12345"})
	if resp.StatusCode != 400 || body["error"].(map[string]any)["code"] != "invalid_password" {
		t.Fatalf("wrong current: %d %v", resp.StatusCode, body)
	}
	// Weak new password.
	resp, _ = e.admin("POST", "/api/v1/auth/password", map[string]string{"current_password": testAdminPassword, "new_password": "short"})
	if resp.StatusCode != 400 {
		t.Fatalf("weak password accepted: %d", resp.StatusCode)
	}
	// Success rotates session and csrf.
	resp, body = e.admin("POST", "/api/v1/auth/password", map[string]string{"current_password": testAdminPassword, "new_password": "new-password-12345"})
	if resp.StatusCode != 200 {
		t.Fatalf("password change: %d %v", resp.StatusCode, body)
	}
	newCSRF := body["csrf_token"].(string)
	if newCSRF == e.csrf || newCSRF == "" {
		t.Fatalf("csrf not rotated")
	}
	e.csrf = newCSRF
	// New password persisted as bcrypt hash; config still valid.
	if !auth.CheckPassword(e.store.Current().Admin.PasswordHash, "new-password-12345") {
		t.Fatal("new password hash not stored")
	}
	resp, _ = e.admin("GET", "/api/v1/status", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("new session invalid: %d", resp.StatusCode)
	}
}
