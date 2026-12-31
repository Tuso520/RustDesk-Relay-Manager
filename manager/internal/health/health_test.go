package health

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func baseParams() Params {
	return Params{
		Timeout: 300 * time.Millisecond, FailureThreshold: 3, RecoveryThreshold: 2,
		DegradedAfterFailures: 1, DegradedLatency: 500 * time.Millisecond, MaxConcurrency: 8,
	}
}

func TestTransitionDebounce(t *testing.T) {
	p := baseParams()
	now := time.Now()
	var s State

	fail := Result{OK: false, Error: "tcp: refused"}
	ok := Result{OK: true, LatencyMs: 1.5}

	// Unknown + first failure -> Degraded (not Offline yet).
	s = Transition(s, fail, p, now)
	if s.Status != StatusDegraded || s.ConsecutiveFailures != 1 {
		t.Fatalf("after 1 failure: %+v", s)
	}
	s = Transition(s, fail, p, now.Add(time.Second))
	if s.Status != StatusDegraded || s.ConsecutiveFailures != 2 {
		t.Fatalf("after 2 failures: %+v", s)
	}
	s = Transition(s, fail, p, now.Add(2*time.Second))
	if s.Status != StatusOffline || s.LastChange.IsZero() {
		t.Fatalf("after 3 failures want offline: %+v", s)
	}
	// Offline -> first success keeps offline (recovery threshold 2).
	s = Transition(s, ok, p, now.Add(3*time.Second))
	if s.Status != StatusOffline || s.ConsecutiveSuccesses != 1 || s.LatencyMs != 1.5 {
		t.Fatalf("offline + 1 success: %+v", s)
	}
	s = Transition(s, ok, p, now.Add(4*time.Second))
	if s.Status != StatusOnline || s.ConsecutiveSuccesses != 2 {
		t.Fatalf("offline + 2 successes want online: %+v", s)
	}
	if s.LastOnline.IsZero() || s.TotalChecks != 5 || s.TotalFailures != 3 {
		t.Fatalf("counters wrong: %+v", s)
	}
	// Online + single failure -> Degraded, not Offline.
	s = Transition(s, fail, p, now.Add(5*time.Second))
	if s.Status != StatusDegraded || s.ConsecutiveFailures != 1 {
		t.Fatalf("online + 1 failure want degraded: %+v", s)
	}
	// Single success from Degraded is not enough to return Online.
	s = Transition(s, ok, p, now.Add(6*time.Second))
	if s.Status != StatusDegraded {
		t.Fatalf("degraded + 1 success should stay degraded: %+v", s)
	}
	s = Transition(s, ok, p, now.Add(7*time.Second))
	if s.Status != StatusOnline {
		t.Fatalf("degraded + 2 successes want online: %+v", s)
	}
	// High latency marks Online -> Degraded, then recovers after threshold successes.
	slow := Result{OK: true, LatencyMs: 800}
	s = Transition(s, slow, p, now.Add(8*time.Second))
	if s.Status != StatusDegraded {
		t.Fatalf("slow success want degraded: %+v", s)
	}
	s = Transition(s, ok, p, now.Add(9*time.Second))
	s = Transition(s, ok, p, now.Add(10*time.Second))
	if s.Status != StatusOnline {
		t.Fatalf("latency degraded should recover: %+v", s)
	}
	// Latency degradation disabled with threshold 0.
	p2 := p
	p2.DegradedLatency = 0
	s2 := Transition(State{Status: StatusOnline}, slow, p2, now)
	if s2.Status != StatusOnline {
		t.Fatalf("latency threshold 0 should disable latency degradation: %+v", s2)
	}
	// FailureThreshold=1 -> straight to Offline.
	p3 := p
	p3.FailureThreshold = 1
	s3 := Transition(State{Status: StatusUnknown}, fail, p3, now)
	if s3.Status != StatusOffline {
		t.Fatalf("threshold 1 should go straight offline: %+v", s3)
	}
}

func TestAddressAllowedPolicy(t *testing.T) {
	deny := []netip.Prefix{netip.MustParsePrefix("10.10.0.0/16")}
	cases := []struct {
		ip        string
		allowLink bool
		ok        bool
	}{
		{"203.0.113.5", false, true},
		{"10.1.2.3", false, true}, // private allowed (LAN relays)
		{"10.10.5.5", false, false},
		{"169.254.169.254", false, false},
		{"169.254.169.254", true, true},
		{"fe80::1", false, false},
		{"0.0.0.0", false, false},
		{"224.0.0.1", false, false},
		{"::1", false, true},
	}
	for _, tc := range cases {
		got := AddressAllowed(netip.MustParseAddr(tc.ip), tc.allowLink, deny)
		if got != tc.ok {
			t.Errorf("AddressAllowed(%s, link=%v)=%v want %v", tc.ip, tc.allowLink, got, tc.ok)
		}
	}
}

func startListener(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func TestProber(t *testing.T) {
	host, port := startListener(t)
	p := &Prober{}
	res := p.Probe(context.Background(), host, port, time.Second, false, nil)
	if !res.OK || res.LatencyMs <= 0 || res.Error != "" || !res.DNSOK {
		t.Fatalf("probe open port: %+v", res)
	}
	res = p.Probe(context.Background(), host, closedPort(t), time.Second, false, nil)
	if res.OK || res.Error == "" || !res.DNSOK {
		t.Fatalf("probe closed port should fail: %+v", res)
	}
	// DNS failure.
	pDNS := &Prober{LookupFn: func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return nil, errors.New("no such host")
	}}
	res = pDNS.Probe(context.Background(), "missing.example", 21117, time.Second, false, nil)
	if res.OK || res.DNSOK || len(res.Error) < 4 || res.Error[:4] != "dns:" {
		t.Fatalf("dns failure probe: %+v", res)
	}
	// SSRF guard: DNS answer pointing at link-local must be blocked before dialing.
	pLink := &Prober{LookupFn: func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	}}
	res = pLink.Probe(context.Background(), "metadata.example", 80, time.Second, false, nil)
	if res.OK || res.Error == "" || len(res.Error) < 7 || res.Error[:7] != "blocked" {
		t.Fatalf("link-local target must be blocked: %+v", res)
	}
	// DNS returns multiple addresses: denied ones are filtered, allowed one is dialed (pinned).
	pMixed := &Prober{LookupFn: func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}}
	res = pMixed.Probe(context.Background(), "mixed.example", port, time.Second, false, nil)
	if !res.OK {
		t.Fatalf("allowed address among candidates should be dialed: %+v", res)
	}
	// Deny CIDR blocks even a reachable listener.
	pDeny := &Prober{}
	res = pDeny.Probe(context.Background(), "127.0.0.1", port, time.Second, false, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if res.OK {
		t.Fatalf("deny_cidrs should block: %+v", res)
	}
}

func TestCheckerCycleAndRecovery(t *testing.T) {
	host, port := startListener(t)
	badPort := closedPort(t)
	var healthy atomic.Bool
	healthy.Store(true)
	lookup := func(ctx context.Context, h string) ([]net.IPAddr, error) {
		switch h {
		case "flaky.example":
			if !healthy.Load() {
				return nil, errors.New("dns: simulated outage")
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		case "slow.example":
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP(h)}}, nil
	}
	prober := &Prober{LookupFn: lookup}
	p := baseParams()
	p.Timeout = 150 * time.Millisecond
	p.MaxConcurrency = 2
	targets := []Target{
		{ID: "good", Host: host, Port: port},
		{ID: "flaky", Host: "flaky.example", Port: port},
		{ID: "slow", Host: "slow.example", Port: port},
		{ID: "dead", Host: host, Port: badPort},
	}
	var mu sync.Mutex
	cur := targets
	c := NewChecker(
		func() []Target { mu.Lock(); defer mu.Unlock(); return append([]Target(nil), cur...) },
		func() Params { return p },
		func() time.Duration { return time.Second },
		prober, nil,
	)
	ctx := context.Background()

	start := time.Now()
	c.RunCycle(ctx)
	elapsed := time.Since(start)
	if elapsed > 700*time.Millisecond {
		t.Fatalf("cycle blocked by slow node: %v", elapsed)
	}
	snap := c.Snapshot()
	if snap["good"].Status != StatusOnline {
		t.Fatalf("good node: %+v", snap["good"])
	}
	if snap["flaky"].Status != StatusOnline {
		t.Fatalf("flaky node: %+v", snap["flaky"])
	}
	if snap["slow"].Status == StatusOnline {
		t.Fatalf("slow node should not be online: %+v", snap["slow"])
	}
	if snap["dead"].Status != StatusDegraded {
		t.Fatalf("dead node after 1 failure want degraded: %+v", snap["dead"])
	}

	healthy.Store(false)
	c.RunCycle(ctx) // flaky fails 1 -> degraded; dead fails 2 -> degraded
	c.RunCycle(ctx) // flaky fails 2; dead fails 3 -> offline
	snap = c.Snapshot()
	if snap["flaky"].Status != StatusDegraded {
		t.Fatalf("flaky after 2 failures want degraded: %+v", snap["flaky"])
	}
	if snap["dead"].Status != StatusOffline {
		t.Fatalf("dead after 3 failures want offline: %+v", snap["dead"])
	}

	// Manual check of an online node keeps it online; unknown node reports not found.
	st, ok := c.CheckNow(ctx, "good")
	if !ok || st.Status != StatusOnline {
		t.Fatalf("manual check: %+v ok=%v", st, ok)
	}
	if _, ok := c.CheckNow(ctx, "nope"); ok {
		t.Fatal("unknown node should return ok=false")
	}

	// Recovery requires recovery_threshold consecutive successes.
	healthy.Store(true)
	c.RunCycle(ctx)
	if st, _ := c.Get("flaky"); st.Status != StatusDegraded {
		t.Fatalf("flaky after 1 success should stay degraded: %+v", st)
	}
	c.RunCycle(ctx)
	if st, _ := c.Get("flaky"); st.Status != StatusOnline {
		t.Fatalf("flaky after 2 successes want online: %+v", st)
	}

	// Removed targets are pruned from the snapshot.
	mu.Lock()
	cur = []Target{targets[0]}
	mu.Unlock()
	c.RunCycle(ctx)
	snap = c.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("prune failed: %v", snap)
	}
	if _, ok := snap["flaky"]; ok {
		t.Fatal("flaky should be pruned")
	}
	if stats := c.Stats(); stats.Cycles == 0 || stats.ChecksTotal == 0 || stats.LastCycleAt.IsZero() {
		t.Fatalf("stats: %+v", stats)
	}
}
