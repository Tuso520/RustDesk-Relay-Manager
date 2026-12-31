// Package runner launches the real relay-manager binary for black-box integration,
// fault and performance tests. It uses only the standard library.
package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const AdminPassword = "blackbox-admin-pass-1"

// Binary returns the path to the relay-manager binary under test.
func Binary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("RRM_BIN"); p != "" {
		return p
	}
	_, file, _, _ := runtime.Caller(0)
	// tests/internal/runner/runner.go -> repo root is three levels up.
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	p := filepath.Join(root, "build", "relay-manager")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("relay-manager binary not found at %s (set RRM_BIN or run scripts/build.sh first): %v", p, err)
	}
	return p
}

// FreePort asks the OS for an unused TCP port and releases it.
func FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// StartRelay starts a TCP listener that accepts and immediately closes connections,
// simulating a reachable relay port for health probing. It returns the listen address.
func StartRelay(t *testing.T) (string, *Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &Listener{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String(), l
}

// Listener is a controllable fake relay port.
type Listener struct {
	counter
	ln net.Listener
}

type counter struct {
	mu sync.Mutex
	n  int64
}

func (c *counter) add(d int64) {
	c.mu.Lock()
	c.n += d
	c.mu.Unlock()
}

// Accepts returns how many TCP connections were accepted (health probes).
func (l *Listener) Accepts() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

// Close stops listening (simulates relay node outage for new connections).
func (l *Listener) Close() { _ = l.ln.Close() }

// Manager is a running relay-manager process.
type Manager struct {
	t             *testing.T
	Dir           string
	ConfigPath    string
	LogPath       string
	Port          int
	BaseURL       string
	AdminPassword string
	HookToken     string
	cmd           *exec.Cmd
	logFile       *os.File
	logMu         sync.Mutex
	done          chan error
	Stopped       bool
}

// Options configures a test manager instance.
type Options struct {
	Dir           string
	ConfigYAML    string
	Env           map[string]string
	AdminPassword string
	HookToken     string
	SkipReady     bool
	// PreserveLog keeps stdout/stderr in Manager.Log() instead of a file.
	LogPath string
}

// Start writes the config, launches the binary and waits for /readyz.
func Start(t *testing.T, opts Options) *Manager {
	t.Helper()
	if opts.Dir == "" {
		opts.Dir = t.TempDir()
	}
	if opts.AdminPassword == "" {
		opts.AdminPassword = AdminPassword
	}
	cfgPath := filepath.Join(opts.Dir, "config.yaml")
	if opts.ConfigYAML != "" {
		if err := os.WriteFile(cfgPath, []byte(opts.ConfigYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	port := portFromYAML(opts.ConfigYAML)
	if port == 0 {
		t.Fatal("config must contain a listen port")
	}
	return StartExisting(t, opts, cfgPath, port)
}

// StartExisting launches the binary against an existing config file (restart scenarios).
func StartExisting(t *testing.T, opts Options, cfgPath string, port int) *Manager {
	t.Helper()
	if opts.AdminPassword == "" {
		opts.AdminPassword = AdminPassword
	}
	logPath := opts.LogPath
	if logPath == "" {
		logPath = filepath.Join(opts.Dir, "manager-process.log")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{
		t: t, Dir: opts.Dir, ConfigPath: cfgPath, LogPath: logPath, Port: port,
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d", port), AdminPassword: opts.AdminPassword, HookToken: opts.HookToken,
		logFile: logFile, done: make(chan error, 1),
	}
	cmd := exec.Command(Binary(t), "-config", cfgPath)
	cmd.Dir = opts.Dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	env := os.Environ()
	env = append(env, "RRM_ADMIN_PASSWORD="+opts.AdminPassword)
	env = append(env, "RRM_VERSIONS_FILE="+filepath.Join(opts.Dir, "versions.json"))
	for _, k := range []string{"RRM_HOOK_TOKEN", "RRM_GEOIP_LICENSE_KEY"} {
		env = append(env, k+"=")
	}
	if opts.HookToken != "" {
		env = append(env, "RRM_HOOK_TOKEN="+opts.HookToken)
	}
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatalf("start relay-manager: %v", err)
	}
	m.cmd = cmd
	go func() { m.done <- cmd.Wait() }()
	t.Cleanup(func() { m.Stop() })
	if !opts.SkipReady {
		m.WaitReady(8 * time.Second)
	}
	return m
}

// WaitReady polls /readyz until 200 or the process exits.
func (m *Manager) WaitReady(timeout time.Duration) {
	m.t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-m.done:
			m.t.Fatalf("relay-manager exited during startup: %v\nlog:\n%s", err, m.Log())
		default:
		}
		resp, err := client.Get(m.BaseURL + "/readyz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	m.t.Fatalf("relay-manager not ready within %s\nlog:\n%s", timeout, m.Log())
}

// Log returns captured process output.
func (m *Manager) Log() string {
	data, err := os.ReadFile(m.LogPath)
	if err != nil {
		return ""
	}
	if len(data) > 20000 {
		data = data[len(data)-20000:]
	}
	return string(data)
}

// PID returns the process id (0 when stopped).
func (m *Manager) PID() int {
	if m.cmd == nil || m.cmd.Process == nil {
		return 0
	}
	return m.cmd.Process.Pid
}

// Stop terminates the process with SIGTERM and waits for a clean exit.
func (m *Manager) Stop() error {
	if m.Stopped || m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	m.Stopped = true
	_ = m.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-m.done:
		_ = m.logFile.Close()
		return err
	case <-time.After(4 * time.Second):
		_ = m.cmd.Process.Kill()
		err := <-m.done
		_ = m.logFile.Close()
		return err
	}
}

// Kill terminates the process abruptly (SIGKILL).
func (m *Manager) Kill() {
	if m.Stopped || m.cmd == nil || m.cmd.Process == nil {
		return
	}
	m.Stopped = true
	_ = m.cmd.Process.Kill()
	<-m.done
	_ = m.logFile.Close()
}

// RSSKB returns the process resident set size in KiB using ps.
func (m *Manager) RSSKB() int64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(m.PID())).Output()
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return v
}

// CPUPercent returns the process CPU usage as reported by ps (lifetime average).
func (m *Manager) CPUPercent() float64 {
	out, err := exec.Command("ps", "-o", "%cpu=", "-p", strconv.Itoa(m.PID())).Output()
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return v
}

func portFromYAML(cfg string) int {
	for _, line := range strings.Split(cfg, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "listen:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "listen:"))
			v = strings.Trim(v, "\"'")
			if _, portStr, err := net.SplitHostPort(v); err == nil {
				p, _ := strconv.Atoi(portStr)
				return p
			}
		}
	}
	return 0
}

// Client is an authenticated admin HTTP client.
type Client struct {
	t     *testing.T
	Base  string
	HTTP  *http.Client
	CSRF  string
	Token string
}

// Login authenticates as admin and returns a cookie-jar client carrying the CSRF token.
func (m *Manager) Login() *Client {
	c := m.NewHTTPClient()
	resp, body, _ := c.Do("POST", "/api/v1/auth/login", map[string]string{"password": m.AdminPassword}, nil)
	if resp.StatusCode != 200 {
		m.t.Fatalf("login failed: %d %v\nlog:\n%s", resp.StatusCode, body, m.Log())
	}
	c.CSRF, _ = body["csrf_token"].(string)
	return c
}

// NewHTTPClient returns a client sharing the manager's cookie jar but without login.
func (m *Manager) NewHTTPClient() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{t: m.t, Base: m.BaseURL, HTTP: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

// Do performs a JSON request; mutating requests automatically include the CSRF header.
func (c *Client) Do(method, path string, body any, headers map[string]string) (*http.Response, map[string]any, []byte) {
	c.t.Helper()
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
	req, err := http.NewRequest(method, c.Base+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" && method != "HEAD" && c.CSRF != "" {
		req.Header.Set("X-CSRF-Token", c.CSRF)
	}
	if c.Token != "" {
		req.Header.Set("X-RRM-Token", c.Token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp, out, data
}

// Select calls the hook scheduling endpoint.
func (m *Manager) Select(sourceIP, targetIP, token string) (int, map[string]any) {
	c := m.NewHTTPClient()
	c.Token = token
	_, body, _ := c.Do("POST", "/api/v1/relay/select", map[string]string{
		"source_ip": sourceIP, "target_ip": targetIP, "request_id": "blackbox-test",
	}, nil)
	status := 0
	if b, ok := body["status"].(string); ok && b != "" {
		status = 200
	}
	return status, body
}

// WaitNodesOnline polls the admin API until all nodes report the wanted status.
func (m *Manager) WaitNodesOnline(c *Client, want int, timeout time.Duration) {
	m.t.Helper()
	deadline := time.Now().Add(timeout)
	var last []any
	for time.Now().Before(deadline) {
		_, body, _ := c.Do("GET", "/api/v1/nodes", nil, nil)
		if nodes, ok := body["nodes"].([]any); ok {
			last = nodes
			online := 0
			for _, n := range nodes {
				if nm, ok := n.(map[string]any); ok && nm["status"] == "online" {
					online++
				}
			}
			if online == want {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	m.t.Fatalf("expected %d online nodes, last state: %v\nlog:\n%s", want, last, m.Log())
}

// NodeDef describes one relay node in a generated test config.
type NodeDef struct {
	ID, Name, Address, Country, Region string
	Weight, Priority                   int
	Disabled                           bool
	Backup                             bool
}

// GeoOverrideDef maps a CIDR to a country in a generated test config.
type GeoOverrideDef struct {
	CIDR, Country string
}

// ConfigOptions parameterizes the generated YAML test config.
type ConfigOptions struct {
	Port                  int
	Nodes                 []NodeDef
	RegionalCost          map[string]map[string]int
	DefaultNode           string
	Weights               [3]int // geography, health, node_weight (zero value -> 70/20/10)
	HealthIntervalSeconds int
	HealthTimeoutMs       int
	HealthConcurrency     int
	GeoDatabase           string
	GeoOverrides          []GeoOverrideDef
	LogFile               string
	LogLevel              string
	MemoryEntries         int
	RetentionDays         int
	GeoAutoUpdate         bool
	UpdateURL             string
}

// Config renders a complete YAML configuration accepted by relay-manager -check-config.
func Config(o ConfigOptions) string {
	var b strings.Builder
	interval := o.HealthIntervalSeconds
	if interval == 0 {
		interval = 1
	}
	timeout := o.HealthTimeoutMs
	if timeout == 0 {
		timeout = 300
	}
	conc := o.HealthConcurrency
	if conc == 0 {
		conc = 16
	}
	weights := o.Weights
	if weights[0]+weights[1]+weights[2] == 0 {
		weights = [3]int{70, 20, 10}
	}
	logFile := o.LogFile
	if logFile == "" {
		logFile = "none"
	}
	logLevel := o.LogLevel
	if logLevel == "" {
		logLevel = "info"
	}
	retention := o.RetentionDays
	if retention == 0 {
		retention = 2
	}
	mem := o.MemoryEntries
	if mem == 0 {
		mem = 300
	}
	db := o.GeoDatabase
	if db == "" {
		db = "./data/missing.mmdb"
	}
	fmt.Fprintf(&b, "version: 1\n")
	fmt.Fprintf(&b, "server:\n  enabled: true\n  listen: \"127.0.0.1:%d\"\n  log_level: %s\n", o.Port, logLevel)
	fmt.Fprintf(&b, "hook:\n  timeout_ms: 30\n  max_timeout_ms: 50\n  fallback: official\n")
	fmt.Fprintf(&b, "health:\n  interval_seconds: %d\n  timeout_ms: %d\n  failure_threshold: 2\n  recovery_threshold: 2\n  degraded_after_failures: 1\n  degraded_latency_ms: 500\n  max_concurrency: %d\n", interval, timeout, conc)
	fmt.Fprintf(&b, "geoip:\n  database: %q\n  auto_update: %t\n  cache_ttl_seconds: 60\n  cache_size: 256\n  update_interval_hours: 24\n  update_timeout_seconds: 10\n", db, o.GeoAutoUpdate)
	if o.UpdateURL != "" {
		fmt.Fprintf(&b, "  update_url: %q\n", o.UpdateURL)
	}
	if len(o.GeoOverrides) > 0 {
		b.WriteString("  overrides:\n")
		for _, ov := range o.GeoOverrides {
			fmt.Fprintf(&b, "    - cidr: %q\n      country: %s\n", ov.CIDR, ov.Country)
		}
	}
	fmt.Fprintf(&b, "scheduler:\n  strategy: geo_weighted\n  default_node: %s\n  weights:\n    geography: %d\n    health: %d\n    node_weight: %d\n  default_region_cost: 50\n  same_country_cost: 5\n  same_region_cost: 25\n  unknown_country_cost: 50\n", o.DefaultNode, weights[0], weights[1], weights[2])
	b.WriteString("nodes:\n")
	for _, n := range o.Nodes {
		region := n.Region
		if region == "" {
			region = n.Country
		}
		weight := n.Weight
		if weight == 0 {
			weight = 100
		}
		priority := n.Priority
		if priority == 0 {
			priority = 10
		}
		fmt.Fprintf(&b, "  - id: %s\n    name: %q\n    address: %s\n", n.ID, n.Name, n.Address)
		if n.Country != "" {
			fmt.Fprintf(&b, "    country: %s\n", n.Country)
		}
		if region != "" {
			fmt.Fprintf(&b, "    region: %s\n", region)
		}
		fmt.Fprintf(&b, "    enabled: %t\n    weight: %d\n    priority: %d\n    backup: %t\n", !n.Disabled, weight, priority, n.Backup)
	}
	b.WriteString("regional_cost:\n")
	countries := make([]string, 0, len(o.RegionalCost))
	for c := range o.RegionalCost {
		countries = append(countries, c)
	}
	sortStrings(countries)
	for _, c := range countries {
		fmt.Fprintf(&b, "  %s:\n", c)
		row := o.RegionalCost[c]
		ids := make([]string, 0, len(row))
		for id := range row {
			ids = append(ids, id)
		}
		sortStrings(ids)
		for _, id := range ids {
			fmt.Fprintf(&b, "    %s: %d\n", id, row[id])
		}
	}
	fmt.Fprintf(&b, "logging:\n  file: %q\n  retention_days: %d\n  max_total_size_mb: 10\n  max_file_size_mb: 2\n  memory_entries: %d\n  anonymize_ip: true\n", logFile, retention, mem)
	return b.String()
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
