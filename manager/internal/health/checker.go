package health

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/logging"
)

// Target describes one node to probe.
type Target struct {
	ID   string
	Host string
	Port int
}

// Prober performs DNS resolution and a TCP connect probe with SSRF guards.
// Resolved addresses are validated once and dialed directly (pinned), which prevents
// DNS-rebinding from redirecting probes to a different address between check and dial.
type Prober struct {
	// Resolver is optional; nil uses net.DefaultResolver.
	Resolver *net.Resolver
	// Dialer is optional; nil uses a fresh net.Dialer.
	Dialer *net.Dialer
	// LookupFn overrides DNS resolution (tests).
	LookupFn func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func (p *Prober) lookup(ctx context.Context, host string) ([]net.IPAddr, error) {
	if p.LookupFn != nil {
		return p.LookupFn(ctx, host)
	}
	r := p.Resolver
	if r == nil {
		r = net.DefaultResolver
	}
	return r.LookupIPAddr(ctx, host)
}

// AddressAllowed applies the probe address policy. Link-local, multicast and unspecified
// targets are rejected unless explicitly allowed; configured deny CIDRs are always rejected.
func AddressAllowed(ip netip.Addr, allowLinkLocal bool, deny []netip.Prefix) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		if !allowLinkLocal {
			return false
		}
	}
	for _, pfx := range deny {
		if pfx.Contains(ip) {
			return false
		}
	}
	return true
}

// Probe resolves host and attempts a TCP connection to port within timeout.
func (p *Prober) Probe(ctx context.Context, host string, port int, timeout time.Duration, allowLinkLocal bool, deny []netip.Prefix) Result {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	// Direct IP literal: no DNS involved.
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !AddressAllowed(ip, allowLinkLocal, deny) {
			return Result{OK: false, Error: "blocked: target address is not permitted by policy", DNSOK: true}
		}
		return p.dial(ctx, ip, port, timeout, true)
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	addrs, err := p.lookup(lctx, host)
	cancel()
	if err != nil {
		return Result{OK: false, Error: "dns: " + trimErr(err)}
	}
	var candidates []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if seen[ip] {
			continue
		}
		seen[ip] = true
		if AddressAllowed(ip, allowLinkLocal, deny) {
			candidates = append(candidates, ip)
		}
	}
	if len(candidates) == 0 {
		return Result{OK: false, Error: "blocked: no permitted address for host", DNSOK: true}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Less(candidates[j]) })
	if len(candidates) > 4 {
		candidates = candidates[:4]
	}
	last := Result{OK: false, Error: "tcp: no address attempted", DNSOK: true}
	perTry := timeout / time.Duration(len(candidates))
	if perTry < 100*time.Millisecond {
		perTry = timeout
	}
	for _, ip := range candidates {
		r := p.dial(ctx, ip, port, perTry, true)
		if r.OK {
			return r
		}
		last = r
		if ctx.Err() != nil {
			break
		}
	}
	return last
}

func (p *Prober) dial(ctx context.Context, ip netip.Addr, port int, timeout time.Duration, dnsOK bool) Result {
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialer := p.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	start := time.Now()
	conn, err := dialer.DialContext(dctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	elapsed := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		msg := "tcp: " + trimErr(err)
		if errors.Is(dctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			msg = fmt.Sprintf("tcp: timeout after %s", timeout)
		}
		return Result{OK: false, LatencyMs: 0, Error: msg, DNSOK: dnsOK}
	}
	_ = conn.Close()
	return Result{OK: true, LatencyMs: elapsed, DNSOK: dnsOK}
}

func trimErr(err error) string {
	msg := err.Error()
	if len(msg) > 160 {
		msg = msg[:160]
	}
	return msg
}

// Stats holds checker loop statistics.
type Stats struct {
	Cycles            uint64    `json:"cycles"`
	LastCycleMs       float64   `json:"last_cycle_ms"`
	LastCycleAt       time.Time `json:"last_cycle_at"`
	ChecksTotal       uint64    `json:"checks_total"`
	ProbesInFlight    int64     `json:"probes_in_flight"`
	LastCycleDuration float64   `json:"last_cycle_duration_ms"`
}

// Checker runs periodic health probes and owns the debounced node states.
type Checker struct {
	targetsFn  func() []Target
	paramsFn   func() Params
	intervalFn func() time.Duration
	prober     *Prober
	log        *logging.Logger

	mu       sync.Mutex
	states   map[string]State
	snapshot atomic.Pointer[map[string]State]

	cycleRunning atomic.Bool
	inFlight     atomic.Int64
	cycles       atomic.Uint64
	checksTotal  atomic.Uint64
	lastCycleMs  atomic.Uint64 // stored as duration milliseconds * 1000
	lastCycleAt  atomic.Int64  // unix nanoseconds

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewChecker creates a checker. targetsFn, paramsFn and intervalFn are called per cycle so
// configuration changes (hot reload) take effect without restart.
func NewChecker(targetsFn func() []Target, paramsFn func() Params, intervalFn func() time.Duration, prober *Prober, log *logging.Logger) *Checker {
	if prober == nil {
		prober = &Prober{}
	}
	c := &Checker{
		targetsFn: targetsFn, paramsFn: paramsFn, intervalFn: intervalFn, prober: prober, log: log,
		states: make(map[string]State), stopCh: make(chan struct{}),
	}
	empty := map[string]State{}
	c.snapshot.Store(&empty)
	return c
}

// Start launches the periodic probe loop.
func (c *Checker) Start(ctx context.Context) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.RunCycle(ctx)
		for {
			iv := c.interval()
			t := time.NewTimer(iv)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-c.stopCh:
				t.Stop()
				return
			case <-t.C:
				c.RunCycle(ctx)
			}
		}
	}()
}

func (c *Checker) interval() time.Duration {
	var iv time.Duration
	if c.intervalFn != nil {
		iv = c.intervalFn()
	}
	if iv <= 0 {
		iv = 5 * time.Second
	}
	return iv
}

// Stop terminates the loop and waits for an in-flight cycle to finish.
func (c *Checker) Stop() {
	c.stopOnce.Do(func() { close(c.stopCh) })
	c.wg.Wait()
}

// RunCycle probes every configured target once, bounded by max_concurrency.
// Overlapping cycles are skipped so a slow cycle never stacks up.
func (c *Checker) RunCycle(ctx context.Context) {
	if !c.cycleRunning.CompareAndSwap(false, true) {
		return
	}
	defer c.cycleRunning.Store(false)
	start := time.Now()
	targets := c.targetsFn()
	p := c.paramsFn()
	c.prune(targets)
	sem := make(chan struct{}, p.MaxConcurrency)
	var wg sync.WaitGroup
	for _, t := range targets {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(t Target) {
			defer wg.Done()
			defer func() { <-sem }()
			c.inFlight.Add(1)
			res := c.prober.Probe(ctx, t.Host, t.Port, p.Timeout, p.AllowLinkLocal, p.DenyCIDRs)
			c.inFlight.Add(-1)
			c.apply(t.ID, res, p)
		}(t)
	}
	wg.Wait()
	c.cycles.Add(1)
	c.checksTotal.Add(uint64(len(targets)))
	c.lastCycleAt.Store(time.Now().UnixNano())
	c.lastCycleMs.Store(uint64(float64(time.Since(start).Microseconds()) / 1000.0 * 1000))
}

func (c *Checker) prune(targets []Target) {
	ids := make(map[string]bool, len(targets))
	for _, t := range targets {
		ids[t.ID] = true
	}
	c.mu.Lock()
	changed := false
	for id := range c.states {
		if !ids[id] {
			delete(c.states, id)
			changed = true
		}
	}
	if changed {
		c.publishLocked()
	}
	c.mu.Unlock()
}

// apply transitions the state of one node and publishes a fresh copy-on-write snapshot.
func (c *Checker) apply(id string, res Result, p Params) State {
	now := time.Now().UTC()
	c.mu.Lock()
	prev, ok := c.states[id]
	if !ok {
		prev = State{Status: StatusUnknown}
	}
	next := Transition(prev, res, p, now)
	c.states[id] = next
	c.publishLocked()
	c.mu.Unlock()
	if !ok || prev.Status != next.Status {
		if c.log != nil {
			lvl := logging.LevelWarn
			if next.Status == StatusOnline {
				lvl = logging.LevelInfo
			}
			c.log.Log(lvl, "health", "node health status changed",
				map[string]any{"node_id": id, "status": string(next.Status), "previous": string(prev.Status), "latency_ms": next.LatencyMs, "error": next.LastError})
		}
	}
	return next
}

func (c *Checker) publishLocked() {
	cp := make(map[string]State, len(c.states))
	for k, v := range c.states {
		cp[k] = v
	}
	c.snapshot.Store(&cp)
}

// Snapshot returns an immutable view of all node states. Callers must not modify the map.
func (c *Checker) Snapshot() map[string]State {
	p := c.snapshot.Load()
	if p == nil {
		return map[string]State{}
	}
	return *p
}

// Get returns the state of one node.
func (c *Checker) Get(id string) (State, bool) {
	st, ok := c.Snapshot()[id]
	return st, ok
}

// CheckNow probes a single node immediately and applies the result.
func (c *Checker) CheckNow(ctx context.Context, id string) (State, bool) {
	var target *Target
	for _, t := range c.targetsFn() {
		if t.ID == id {
			tt := t
			target = &tt
			break
		}
	}
	if target == nil {
		return State{}, false
	}
	p := c.paramsFn()
	res := c.prober.Probe(ctx, target.Host, target.Port, p.Timeout, p.AllowLinkLocal, p.DenyCIDRs)
	return c.apply(id, res, p), true
}

// Stats returns loop statistics.
func (c *Checker) Stats() Stats {
	lastMs := float64(c.lastCycleMs.Load()) / 1000.0
	at := time.Time{}
	if ns := c.lastCycleAt.Load(); ns != 0 {
		at = time.Unix(0, ns).UTC()
	}
	return Stats{
		Cycles: c.cycles.Load(), LastCycleMs: lastMs, LastCycleAt: at,
		ChecksTotal: c.checksTotal.Load(), ProbesInFlight: c.inFlight.Load(), LastCycleDuration: lastMs,
	}
}
