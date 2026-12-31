package fault

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustdesk-relay-manager/rrm-tests/internal/runner"
)

func twoNodeConfig(t *testing.T, port int, addrA, addrB string, mutate func(*runner.ConfigOptions)) runner.ConfigOptions {
	t.Helper()
	opts := runner.ConfigOptions{
		Port:        port,
		DefaultNode: "sg-01",
		Nodes: []runner.NodeDef{
			{ID: "sg-01", Name: "SG relay", Address: addrA, Country: "SG", Region: "AS"},
			{ID: "my-01", Name: "MY relay", Address: addrB, Country: "MY", Region: "AS"},
		},
		RegionalCost: map[string]map[string]int{
			"TH": {"sg-01": 10, "my-01": 40},
			"MY": {"sg-01": 30, "my-01": 5},
		},
		GeoOverrides: []runner.GeoOverrideDef{{CIDR: "127.0.0.0/8", Country: "TH"}},
	}
	if mutate != nil {
		mutate(&opts)
	}
	return opts
}

func nodeStatus(t *testing.T, c *runner.Client, id string) string {
	t.Helper()
	_, body, _ := c.Do("GET", "/api/v1/nodes", nil, nil)
	for _, n := range body["nodes"].([]any) {
		nm := n.(map[string]any)
		if nm["id"] == id {
			return nm["status"].(string)
		}
	}
	return ""
}

func waitStatus(t *testing.T, c *runner.Client, id, want string, timeout time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < timeout {
		if nodeStatus(t, c, id) == want {
			return time.Since(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("node %s did not reach %q within %s (current %q)", id, want, timeout, nodeStatus(t, c, id))
	return 0
}

// TestRelayOutageAndRecovery covers the primary failover requirement: a relay that goes
// offline is excluded from new sessions within the SLA, and re-enters after recovery.
func TestRelayOutageAndRecovery(t *testing.T) {
	addrA, relayA := runner.StartRelay(t)
	addrB, relayB := runner.StartRelay(t)
	_ = relayB
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, nil)
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)

	// Baseline: TH -> TH prefers sg-01 (geo 10 vs 40).
	_, body := m.Select("127.0.0.1", "127.0.0.2", "fault-token")
	if body["status"] != "ok" || body["node_id"] != "sg-01" {
		t.Fatalf("baseline selection: %v", body)
	}

	// Take relay A down (port closed): sg-01 must be detected offline within 20s.
	relayA.Close()
	offlineAfter := waitStatus(t, c, "sg-01", "offline", 20*time.Second)
	t.Logf("OFFLINE_DETECT_MS=%.0f", float64(offlineAfter.Milliseconds()))
	// New sessions must pick the healthy node.
	_, body = m.Select("127.0.0.1", "127.0.0.2", "fault-token")
	if body["status"] != "ok" || body["node_id"] != "my-01" {
		t.Fatalf("failover selection should use my-01: %v", body)
	}

	// Bring relay A back on the same address: sg-01 must recover within 15s.
	ln, err := net.Listen("tcp", addrA)
	if err != nil {
		t.Fatalf("rebind relay A: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	recoverAfter := waitStatus(t, c, "sg-01", "online", 15*time.Second)
	t.Logf("RECOVERY_DETECT_MS=%.0f", float64(recoverAfter.Milliseconds()))
	_, body = m.Select("127.0.0.1", "127.0.0.2", "fault-token")
	if body["status"] != "ok" || body["node_id"] != "sg-01" {
		t.Fatalf("after recovery sg-01 should be preferred again: %v", body)
	}
}

// TestAllRelaysOfflineReturnsFallback: with no schedulable node the manager answers with a
// well-formed fallback so the hook uses official scheduling; the service stays healthy.
func TestAllRelaysOfflineReturnsFallback(t *testing.T) {
	addrA, relayA := runner.StartRelay(t)
	addrB, relayB := runner.StartRelay(t)
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, nil)
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)
	relayA.Close()
	relayB.Close()
	waitStatus(t, c, "sg-01", "offline", 20*time.Second)
	waitStatus(t, c, "my-01", "offline", 20*time.Second)
	_, body := m.Select("127.0.0.1", "127.0.0.2", "fault-token")
	if body["status"] != "fallback" || body["reason"] != "no_available_node" {
		t.Fatalf("all offline should fallback: %v", body)
	}
	resp, _, _ := c.Do("GET", "/readyz", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("manager must stay ready when all relays are offline: %d", resp.StatusCode)
	}
	_, status, _ := c.Do("GET", "/api/v1/status", nil, nil)
	if status["select"].(map[string]any)["fallback"].(float64) < 1 {
		t.Fatalf("fallback not counted in stats: %v", status["select"])
	}
}

// TestGeoIPCorruptDatabaseKeepsServing: a corrupt/missing MMDB must not prevent scheduling.
func TestGeoIPCorruptDatabaseKeepsServing(t *testing.T) {
	addrA, _ := runner.StartRelay(t)
	addrB, _ := runner.StartRelay(t)
	dir := t.TempDir()
	badDB := filepath.Join(dir, "GeoLite2-Country.mmdb")
	if err := os.WriteFile(badDB, []byte("this is not an mmdb file, just garbage bytes to trigger validation failure"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, func(o *runner.ConfigOptions) {
		o.GeoDatabase = badDB
		o.GeoOverrides = nil // exercise unknown-country path too
		o.DefaultNode = "my-01"
	})
	m := runner.Start(t, runner.Options{Dir: dir, ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)
	_, geo, _ := c.Do("GET", "/api/v1/geoip", nil, nil)
	if geo["available"] != false || geo["last_error"] == nil || geo["last_error"] == "" {
		t.Fatalf("corrupt database should be reported unavailable with error: %v", geo)
	}
	// Scheduling still works via the default strategy (default node my-01).
	_, body := m.Select("8.8.8.8", "1.1.1.1", "fault-token")
	if body["status"] != "ok" || body["node_id"] != "my-01" || body["reason"] != "default_node" {
		t.Fatalf("default strategy broken with corrupt geoip: %v", body)
	}
	// An admin selecting a country explicitly still works.
	_, sim, _ := c.Do("POST", "/api/v1/scheduler/test", map[string]string{"source_country": "TH", "target_country": "TH"}, nil)
	if sim["node_id"] != "sg-01" {
		t.Fatalf("country simulation should still work: %v", sim)
	}
}

// TestConfigErrorsKeepRunning: invalid API updates are rejected without disturbing service.
func TestConfigErrorsKeepRunning(t *testing.T) {
	addrA, _ := runner.StartRelay(t)
	addrB, _ := runner.StartRelay(t)
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, nil)
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)

	_, cfg, _ := c.Do("GET", "/api/v1/config", nil, nil)
	rev := cfg["revision"].(string)
	bad := cfg["config"].(map[string]any)
	bad["health"].(map[string]any)["interval_seconds"] = -5
	resp, _, _ := c.Do("PUT", "/api/v1/config", map[string]any{"config": bad, "revision": rev}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("invalid config accepted: %d", resp.StatusCode)
	}
	// State unchanged and service still selecting.
	_, after, _ := c.Do("GET", "/api/v1/config", nil, nil)
	if after["revision"] != rev {
		t.Fatalf("rejected update changed revision")
	}
	if _, body := m.Select("127.0.0.1", "127.0.0.2", "fault-token"); body["status"] != "ok" {
		t.Fatalf("selection broken after rejected config: %v", body)
	}
	// Stale revision rejected with 409.
	resp, _, _ = c.Do("PUT", "/api/v1/config", map[string]any{"config": cfg["config"], "revision": "0000stale"}, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("stale revision want 409: %d", resp.StatusCode)
	}
}

// TestLogSinkFailureDoesNotAffectScheduling: an unwritable log path must not break service.
func TestLogSinkFailureDoesNotAffectScheduling(t *testing.T) {
	addrA, _ := runner.StartRelay(t)
	addrB, _ := runner.StartRelay(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, func(o *runner.ConfigOptions) {
		o.LogFile = filepath.Join(blocker, "logs", "relay-manager.log") // parent is a regular file
	})
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)
	_, body := m.Select("127.0.0.1", "127.0.0.2", "fault-token")
	if body["status"] != "ok" {
		t.Fatalf("selection broken with unwritable log path: %v", body)
	}
	_, status, _ := c.Do("GET", "/api/v1/status", nil, nil)
	if status["logging"].(map[string]any)["dropped_writes"] == nil {
		t.Fatalf("logging stats missing: %v", status["logging"])
	}
}

// TestConcurrentSelectOverload hammers the select API from many goroutines and asserts
// every answer is a valid JSON decision with bounded latency.
func TestConcurrentSelectOverload(t *testing.T) {
	addrA, _ := runner.StartRelay(t)
	addrB, _ := runner.StartRelay(t)
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, nil)
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)

	const workers = 24
	const perWorker = 150
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns: 64, MaxIdleConnsPerHost: 64, MaxConnsPerHost: 64, IdleConnTimeout: 30 * time.Second,
		},
	}
	ips := []string{"127.0.0.1", "127.0.0.2", "198.51.100.1", "192.0.2.1"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var latencies []time.Duration
	var failures []string
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				body := fmt.Sprintf(`{"source_ip":"%s","target_ip":"%s","request_id":"w%d-%d"}`, ips[(w+i)%len(ips)], ips[(w+i+1)%len(ips)], w, i)
				req, _ := http.NewRequest("POST", m.BaseURL+"/api/v1/relay/select", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-RRM-Token", "fault-token")
				t0 := time.Now()
				resp, err := client.Do(req)
				elapsed := time.Since(t0)
				if err != nil {
					mu.Lock()
					failures = append(failures, err.Error())
					mu.Unlock()
					continue
				}
				data, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				text := string(data)
				if resp.StatusCode != 200 || (!strings.Contains(text, `"status":"ok"`) && !strings.Contains(text, `"status":"fallback"`)) {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, text))
					mu.Unlock()
					continue
				}
				local = append(local, elapsed)
			}
			mu.Lock()
			latencies = append(latencies, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	total := time.Since(start)
	if len(failures) > 0 {
		t.Fatalf("%d/%d requests failed, first: %s", len(failures), workers*perWorker, failures[0])
	}
	if len(latencies) != workers*perWorker {
		t.Fatalf("expected %d successful responses, got %d", workers*perWorker, len(latencies))
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)*50/100]
	p95 := latencies[len(latencies)*95/100]
	p99 := latencies[len(latencies)*99/100]
	rps := float64(len(latencies)) / total.Seconds()
	t.Logf("OVERLOAD workers=%d requests=%d elapsed=%.2fs rps=%.0f p50=%s p95=%s p99=%s max=%s",
		workers, len(latencies), total.Seconds(), rps, p50, p95, p99, latencies[len(latencies)-1])
	if p95 > 50*time.Millisecond {
		t.Fatalf("p95 latency %s exceeds 50ms under overload", p95)
	}
	// Manager still healthy and serving.
	if _, body := m.Select("127.0.0.1", "127.0.0.2", "fault-token"); body["status"] != "ok" {
		t.Fatalf("post-overload selection failed: %v", body)
	}
}

// TestCrashAndRestart: SIGKILL then restart on the same config recovers cleanly.
func TestCrashAndRestart(t *testing.T) {
	addrA, _ := runner.StartRelay(t)
	addrB, _ := runner.StartRelay(t)
	opts := twoNodeConfig(t, runner.FreePort(t), addrA, addrB, nil)
	dir := t.TempDir()
	m := runner.Start(t, runner.Options{Dir: dir, ConfigYAML: runner.Config(opts), HookToken: "fault-token"})
	c := m.Login()
	m.WaitNodesOnline(c, 2, 6*time.Second)
	resp, created, _ := c.Do("POST", "/api/v1/nodes", map[string]any{"id": "cr-01", "name": "crash test", "address": addrA, "country": "ID", "enabled": false}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, created)
	}
	m.Kill() // abrupt termination, no graceful shutdown
	m2 := runner.StartExisting(t, runner.Options{Dir: dir}, m.ConfigPath, opts.Port)
	c2 := m2.Login()
	_, nodes, _ := c2.Do("GET", "/api/v1/nodes", nil, nil)
	if len(nodes["nodes"].([]any)) != 3 {
		t.Fatalf("node changes lost after crash: %v", nodes)
	}
	m2.WaitNodesOnline(c2, 2, 6*time.Second) // two enabled nodes come back online
	if _, body := m2.Select("127.0.0.1", "127.0.0.2", "fault-token"); body["status"] != "ok" {
		t.Fatalf("selection after restart failed: %v", body)
	}
}
