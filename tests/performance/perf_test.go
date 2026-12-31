package performance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustdesk-relay-manager/rrm-tests/internal/runner"
)

// perfConfig builds a 100-node config where every node points at the same local listener
// (distinct relay addresses are irrelevant for scheduling performance; the manager treats
// them as independent nodes).
func perfConfig(t *testing.T, port int, addr string, nodes int) runner.ConfigOptions {
	t.Helper()
	countries := []string{"SG", "MY", "TH", "VN", "ID", "PH", "US", "DE", "GB", "JP", "KR", "IN", "AU", "AE", "OM", "BR"}
	defs := make([]runner.NodeDef, 0, nodes)
	matrix := map[string]map[string]int{"TH": {}, "VN": {}, "US": {}, "SG": {}}
	for i := 0; i < nodes; i++ {
		id := fmt.Sprintf("relay-%03d", i)
		country := countries[i%len(countries)]
		defs = append(defs, runner.NodeDef{ID: id, Name: id, Address: addr, Country: country, Region: "AS"})
		for ci, c := range []string{"TH", "VN", "US", "SG"} {
			matrix[c][id] = ((i*7 + ci*13) % 90) + 5
		}
	}
	return runner.ConfigOptions{
		Port: port, Nodes: defs, RegionalCost: matrix, DefaultNode: "relay-000",
		HealthIntervalSeconds: 5, HealthTimeoutMs: 400, HealthConcurrency: 32,
		GeoOverrides: []runner.GeoOverrideDef{
			{CIDR: "203.0.113.0/24", Country: "TH"},
			{CIDR: "198.51.100.0/24", Country: "VN"},
			{CIDR: "192.0.2.0/24", Country: "US"},
			{CIDR: "192.0.2.128/25", Country: "SG"},
		},
		MemoryEntries: 500,
	}
}

// procStats reads the manager's self-reported RSS and cumulative CPU seconds from /status.
func procStats(c *runner.Client) (rssMB, cpuSec float64) {
	_, st, _ := c.Do("GET", "/api/v1/status", nil, nil)
	if p, ok := st["process"].(map[string]any); ok {
		rssMB, _ = p["rss_mb"].(float64)
		cpuSec, _ = p["cpu_seconds"].(float64)
	}
	return rssMB, cpuSec
}

// TestSelectAPIPerformance measures the standalone scheduling API against the project targets:
//   - throughput >= 1000 req/s
//   - P95 latency <= 10 ms
//   - resident memory <= 100 MB, idle CPU <= 1% of one core
//
// It is skipped unless RRM_PERF=1 because it takes ~25 seconds.
func TestSelectAPIPerformance(t *testing.T) {
	if os.Getenv("RRM_PERF") != "1" {
		t.Skip("set RRM_PERF=1 to run the performance suite")
	}
	addr, _ := runner.StartRelay(t)
	const nodeCount = 100
	port := runner.FreePort(t)
	opts := perfConfig(t, port, addr, nodeCount)
	m := runner.Start(t, runner.Options{ConfigYAML: runner.Config(opts), HookToken: "perf-token"})
	c := m.Login()
	m.WaitNodesOnline(c, nodeCount, 20*time.Second)

	// --- Idle resource window (5s) ---
	time.Sleep(1500 * time.Millisecond) // let the first probe cycles settle
	rssIdle, cpu0 := procStats(c)
	time.Sleep(5 * time.Second)
	rssIdle2, cpuIdle2 := procStats(c)
	idleCPU := (cpuIdle2 - cpu0) / 5.0 * 100.0
	if rssIdle2 > rssIdle {
		rssIdle = rssIdle2
	}

	// --- Load: 10s open-loop from 8 workers ---
	const workers = 8
	const duration = 10 * time.Second
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns: 64, MaxIdleConnsPerHost: 64, MaxConnsPerHost: 64, IdleConnTimeout: 60 * time.Second,
			DisableCompression: true,
		},
	}
	ips := []string{"203.0.113.10", "203.0.113.20", "198.51.100.7", "198.51.100.99", "192.0.2.5", "192.0.2.200", "8.8.8.8", "1.1.1.1"}
	var mu sync.Mutex
	latencies := make([]time.Duration, 0, 40000)
	var errs int
	var fallbacks int
	var wg sync.WaitGroup
	deadline := time.Now().Add(duration)
	_, cpu1 := procStats(c)
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, 4096)
			localErrs := 0
			localFallbacks := 0
			i := 0
			for time.Now().Before(deadline) {
				body := fmt.Sprintf(`{"source_ip":"%s","target_ip":"%s","request_id":"p%d-%d"}`, ips[(w+i)%len(ips)], ips[(w+i+3)%len(ips)], w, i)
				req, _ := http.NewRequest("POST", m.BaseURL+"/api/v1/relay/select", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-RRM-Token", "perf-token")
				t0 := time.Now()
				resp, err := client.Do(req)
				elapsed := time.Since(t0)
				if err != nil {
					localErrs++
					i++
					continue
				}
				data, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					localErrs++
				} else if strings.Contains(string(data), `"status":"fallback"`) {
					localFallbacks++
				} else if !strings.Contains(string(data), `"status":"ok"`) {
					localErrs++
				} else {
					local = append(local, elapsed)
				}
				i++
			}
			mu.Lock()
			latencies = append(latencies, local...)
			errs += localErrs
			fallbacks += localFallbacks
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	total := time.Since(start)
	rssAfterLoad, cpu2 := procStats(c)
	loadCPU := (cpu2 - cpu1) / total.Seconds() * 100.0

	if errs > 0 {
		t.Fatalf("%d request errors under load", errs)
	}
	if len(latencies) == 0 {
		t.Fatal("no successful requests recorded")
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	pct := func(p float64) time.Duration {
		idx := int(float64(len(latencies)-1) * p)
		if idx < 0 {
			idx = 0
		}
		return latencies[idx]
	}
	rps := float64(len(latencies)) / total.Seconds()
	result := map[string]any{
		"timestamp":              time.Now().UTC().Format(time.RFC3339),
		"os_arch":                os.Getenv("RRM_PERF_OS"),
		"node_count":             nodeCount,
		"workers":                workers,
		"duration_seconds":       total.Seconds(),
		"requests_ok":            len(latencies),
		"requests_fallback":      fallbacks,
		"requests_error":         errs,
		"throughput_rps":         rps,
		"latency_p50_ms":         float64(pct(0.50).Microseconds()) / 1000.0,
		"latency_p95_ms":         float64(pct(0.95).Microseconds()) / 1000.0,
		"latency_p99_ms":         float64(pct(0.99).Microseconds()) / 1000.0,
		"latency_max_ms":         float64(latencies[len(latencies)-1].Microseconds()) / 1000.0,
		"rss_idle_mb":            rssIdle,
		"rss_after_load_mb":      rssAfterLoad,
		"idle_cpu_percent":       idleCPU,
		"load_cpu_percent":       loadCPU,
		"latency_samples":        len(latencies),
	}
	raw, _ := json.Marshal(result)
	t.Logf("PERF_RESULT=%s", raw)

	// Targets from the specification (§22).
	if rps < 1000 {
		t.Errorf("throughput %.0f req/s below target 1000 req/s", rps)
	}
	if p95 := pct(0.95); p95 > 10*time.Millisecond {
		t.Errorf("P95 latency %s exceeds target 10ms", p95)
	}
	if rssAfterLoad > 100 {
		t.Errorf("resident memory %.1f MB exceeds target 100MB", rssAfterLoad)
	}
	if rssIdle > 100 {
		t.Errorf("idle resident memory %.1f MB exceeds target 100MB", rssIdle)
	}
	if idleCPU > 1.0 {
		t.Errorf("idle CPU %.2f%% exceeds target 1%%", idleCPU)
	}
}
