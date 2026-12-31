// Package app wires configuration, GeoIP, health checking, scheduling, statistics and
// authentication into one manageable runtime owned by main.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/auth"
	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/geoip"
	"github.com/rustdesk-relay-manager/manager/internal/health"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/metrics"
	"github.com/rustdesk-relay-manager/manager/internal/node"
	"github.com/rustdesk-relay-manager/manager/internal/procstats"
	"github.com/rustdesk-relay-manager/manager/internal/scheduler"
	"github.com/rustdesk-relay-manager/manager/internal/version"
)

const (
	envAdminPassword = "RRM_ADMIN_PASSWORD"
	envHookToken     = "RRM_HOOK_TOKEN"
	envVersionsFile  = "RRM_VERSIONS_FILE"
)

// App is the runtime container for all manager components.
type App struct {
	store  *config.Store
	log    *logging.Logger
	geo    *geoip.Service
	health *health.Checker
	sched  *scheduler.Engine
	stats  *metrics.Stats
	auth   *auth.Manager

	started      time.Time
	hookToken    atomic.Value // string; read by HTTP handlers, updated on config reload
	allowedSrc   []netip.Prefix
	versionsFile string

	generatedPassword string // non-empty only when a password was generated at first start

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// LoggingOptions maps the config logging/level sections to logger options.
func LoggingOptions(c *config.Config) logging.Options {
	file := c.Logging.File
	if strings.EqualFold(file, "none") {
		file = ""
	}
	return logging.Options{
		Level: c.Server.LogLevel, File: file,
		MaxFileSizeMB: c.Logging.MaxFileSizeMB, MaxTotalSizeMB: c.Logging.MaxTotalSizeMB,
		RetentionDays: c.Logging.RetentionDays, MemoryEntries: c.Logging.MemoryEntries,
		AnonymizeIP: c.Logging.AnonymizeIP,
	}
}

// New creates the application components and starts background loops.
func New(ctx context.Context, store *config.Store, log *logging.Logger) (*App, error) {
	cfg := store.Current()
	appCtx, cancel := context.WithCancel(ctx)
	a := &App{
		store: store, log: log, sched: scheduler.New(), stats: metrics.New(),
		started: time.Now(), ctx: appCtx, cancel: cancel,
	}
	a.versionsFile = os.Getenv(envVersionsFile)
	if a.versionsFile == "" {
		a.versionsFile = "data/versions.json"
	}
	for _, s := range cfg.Server.AllowedSources {
		if p, err := netip.ParsePrefix(s); err == nil {
			a.allowedSrc = append(a.allowedSrc, p)
		}
	}
	a.hookToken.Store(strings.TrimSpace(os.Getenv(envHookToken)))
	if tok, _ := a.hookToken.Load().(string); tok == "" && cfg.Server.HookTokenFile != "" {
		if data, err := os.ReadFile(cfg.Server.HookTokenFile); err == nil {
			a.hookToken.Store(strings.TrimSpace(string(data)))
		} else {
			log.Warn("config", "failed to read hook token file; scheduling API will rely on source-address restriction only", "path", cfg.Server.HookTokenFile, "error", err.Error())
		}
	}

	a.auth = auth.New(cfg.Admin.PasswordHash, time.Duration(cfg.Admin.SessionTTLMinutes)*time.Minute)
	if err := a.bootstrapPassword(); err != nil {
		cancel()
		return nil, err
	}

	a.geo = geoip.New(func() config.GeoIPConfig { return store.Current().GeoIP }, log)
	a.health = health.NewChecker(a.healthTargets, a.healthParams, a.healthInterval, nil, log)

	store.OnChange(a.onConfigChange)

	// Background loops.
	a.geo.Start(appCtx)
	a.health.Start(appCtx)
	a.auth.StartCleanup(appCtx)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		store.Watch(appCtx, time.Second)
	}()
	// Initial GeoIP load (Sync tolerates a missing database).
	go a.geo.Sync()

	log.Info("system", "relay manager started",
		"version", version.Version, "commit", version.Commit, "api_version", version.APIVersion,
		"config_revision", store.Revision(), "nodes", len(cfg.Nodes), "listen", cfg.Server.Listen)
	return a, nil
}

func (a *App) bootstrapPassword() error {
	envPw := os.Getenv(envAdminPassword)
	if a.auth.HasPassword() {
		if envPw != "" && !a.auth.VerifyPassword(envPw) {
			// An already persisted hash always wins: env is only a first-start bootstrap input.
			a.log.Info("auth", "admin password already configured; RRM_ADMIN_PASSWORD ignored (change password via the admin API)")
		}
		return nil
	}
	if envPw != "" {
		hash, err := auth.HashPassword(envPw)
		if err != nil {
			return fmt.Errorf("%s: %w", envAdminPassword, err)
		}
		if _, err := a.store.Update("", func(c *config.Config) error {
			c.Admin.PasswordHash = hash
			return nil
		}); err != nil {
			return fmt.Errorf("persist admin password hash: %w", err)
		}
		a.auth.SetPasswordHash(hash)
		a.log.Info("auth", "admin password initialized from environment")
		return nil
	}
	// First start without any configured credential: generate a strong random password,
	// persist only its hash and return the plaintext once for the operator to record.
	pw, err := auth.GeneratePassword(20)
	if err != nil {
		return err
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	if _, err := a.store.Update("", func(c *config.Config) error {
		c.Admin.PasswordHash = hash
		return nil
	}); err != nil {
		return fmt.Errorf("persist generated admin password hash: %w", err)
	}
	a.auth.SetPasswordHash(hash)
	a.generatedPassword = pw
	return nil
}

// BootstrapPassword returns the generated initial password (only non-empty on first start).
func (a *App) BootstrapPassword() string { return a.generatedPassword }

func (a *App) onConfigChange(old, next *config.Config) {
	if a.log != nil {
		a.log.Info("config", "configuration reloaded", "revision", a.store.Revision(), "nodes", len(next.Nodes), "log_level", next.Server.LogLevel)
	}
	a.log.Reconfigure(LoggingOptions(next))
	a.auth.SetTTL(time.Duration(next.Admin.SessionTTLMinutes) * time.Minute)
	if old != nil && old.Server.Listen != next.Server.Listen {
		a.log.Warn("config", "server.listen changed; a restart is required for the new address to take effect", "current", old.Server.Listen, "configured", next.Server.Listen)
	}
	a.hookTokenFromConfigIfNeeded(next)
	// Apply GeoIP settings (overrides, cache, database path) without waiting for the loop.
	a.geo.Sync()
}

func (a *App) hookTokenFromConfigIfNeeded(cfg *config.Config) {
	if strings.TrimSpace(os.Getenv(envHookToken)) != "" {
		return // environment token always wins and is fixed for the process lifetime
	}
	if cfg.Server.HookTokenFile == "" {
		return
	}
	if data, err := os.ReadFile(cfg.Server.HookTokenFile); err == nil {
		a.hookToken.Store(strings.TrimSpace(string(data)))
	}
}

func (a *App) healthTargets() []health.Target {
	nodesCfg := a.store.Current().Nodes
	targets := make([]health.Target, 0, len(nodesCfg))
	for _, n := range nodesCfg {
		host, port := n.HostPort()
		targets = append(targets, health.Target{ID: n.ID, Host: host, Port: port})
	}
	return targets
}

func (a *App) healthParams() health.Params {
	return health.ParamsFromConfig(a.store.Current().Health)
}

func (a *App) healthInterval() time.Duration {
	return time.Duration(a.store.Current().Health.IntervalSeconds) * time.Second
}

// Stop shuts down background loops and the GeoIP service.
func (a *App) Stop() {
	a.cancel()
	a.health.Stop()
	a.geo.Stop()
	a.wg.Wait()
	a.log.Info("system", "relay manager stopped")
}

// Log returns the shared logger.
func (a *App) Log() *logging.Logger { return a.log }

// Store returns the config store.
func (a *App) Store() *config.Store { return a.store }

// Auth returns the auth manager.
func (a *App) Auth() *auth.Manager { return a.auth }

// StatsSnapshot returns the scheduling statistics snapshot.
func (a *App) StatsSnapshot() metrics.Snapshot { return a.stats.Snapshot() }

// StatsRaw exposes the collector (used by node views for per-node selection counts).
func (a *App) StatsRaw() *metrics.Stats { return a.stats }

// HealthStats returns health loop statistics.
func (a *App) HealthStats() health.Stats { return a.health.Stats() }

// HookToken returns the shared token required on the scheduling API (may be empty).
func (a *App) HookToken() string {
	tok, _ := a.hookToken.Load().(string)
	return tok
}

// AllowedSources returns extra CIDRs allowed to call the scheduling API.
func (a *App) AllowedSources() []netip.Prefix { return a.allowedSrc }

// Uptime returns the time since the app started.
func (a *App) Uptime() time.Duration { return time.Since(a.started) }

// LookupCountry resolves an IP to a country code and lookup source.
func (a *App) LookupCountry(ip netip.Addr) (string, string) {
	return a.geo.Lookup(ip)
}

// GeoIPStatus returns the GeoIP subsystem status.
func (a *App) GeoIPStatus() geoip.Status { return a.geo.Status() }

// UpdateGeoIP triggers a synchronous GeoIP database download+verify+swap.
func (a *App) UpdateGeoIP(ctx context.Context) error { return a.geo.Update(ctx) }

// CheckNode probes a node immediately.
func (a *App) CheckNode(ctx context.Context, id string) (health.State, bool) {
	return a.health.CheckNow(ctx, id)
}

// ReloadConfig forces a config reload.
func (a *App) ReloadConfig() error { return a.store.Reload() }

// ChangePassword verifies the old password, stores the new hash and rotates the session.
func (a *App) ChangePassword(oldPassword, newPassword string) (*auth.Session, error) {
	if !a.auth.VerifyPassword(oldPassword) {
		return nil, errors.New("current password is incorrect")
	}
	hash, err := auth.HashPassword(newPassword)
	if err != nil {
		return nil, err
	}
	if _, err := a.store.Update("", func(c *config.Config) error {
		c.Admin.PasswordHash = hash
		return nil
	}); err != nil {
		return nil, err
	}
	a.auth.SetPasswordHash(hash)
	sess, err := a.auth.CreateSession()
	if err != nil {
		return nil, err
	}
	a.log.Info("auth", "admin password changed; all other sessions were invalidated")
	return sess, nil
}

// Snapshot builder ----------------------------------------------------------------

func (a *App) buildSnapshot(cfg *config.Config, hs map[string]health.State) scheduler.Snapshot {
	nodes := make([]scheduler.NodeStatus, 0, len(cfg.Nodes))
	for _, n := range cfg.Nodes {
		h, ok := hs[n.ID]
		if !ok || h.Status == "" {
			h = health.State{Status: health.StatusUnknown}
		}
		nodes = append(nodes, scheduler.NodeStatus{
			ID: n.ID, Address: n.Address, Country: n.Country, Region: n.Region,
			Enabled: n.Enabled, Maintenance: n.Maintenance, Backup: n.Backup,
			Weight: n.Weight, Priority: n.Priority,
			Status: h.Status, LatencyMs: h.LatencyMs, ConsecutiveSuccesses: h.ConsecutiveSuccesses,
		})
	}
	return scheduler.Snapshot{
		Nodes: nodes, RegionalCost: cfg.RegionalCost, Weights: cfg.Scheduler.Weights,
		DefaultNode:       cfg.Scheduler.DefaultNode,
		DefaultRegionCost: cfg.Scheduler.DefaultRegionCost, SameCountryCost: cfg.Scheduler.SameCountryCost,
		SameRegionCost: cfg.Scheduler.SameRegionCost, UnknownCountryCost: cfg.Scheduler.UnknownCountryCost,
		Rules: cfg.Scheduler.Rules, RecoveryThreshold: cfg.Health.RecoveryThreshold,
	}
}

// SelectOutput is the full outcome of a relay selection.
type SelectOutput struct {
	Status        string
	NodeID        string
	Relay         string
	Reason        string
	SourceCountry string
	TargetCountry string
	SourceLookup  string
	TargetLookup  string
	Scores        []scheduler.NodeScore
	Duration      time.Duration
}

// SelectForIPs resolves both IPs via GeoIP and selects a relay.
func (a *App) SelectForIPs(sourceIP, targetIP netip.Addr, requestID string) SelectOutput {
	start := time.Now()
	srcCountry, srcLookup := a.geo.Lookup(sourceIP)
	tgtCountry, tgtLookup := a.geo.Lookup(targetIP)
	out := a.evaluate(srcCountry, tgtCountry, start)
	out.SourceLookup = srcLookup
	out.TargetLookup = tgtLookup
	a.recordSelection(out, requestID, sourceIP.String(), targetIP.String())
	return out
}

// SelectForCountries evaluates with directly supplied country codes (simulation API).
func (a *App) SelectForCountries(srcCountry, tgtCountry string) SelectOutput {
	start := time.Now()
	out := a.evaluate(strings.ToUpper(strings.TrimSpace(srcCountry)), strings.ToUpper(strings.TrimSpace(tgtCountry)), start)
	out.SourceLookup = "input"
	out.TargetLookup = "input"
	return out
}

func (a *App) evaluate(srcCountry, tgtCountry string, start time.Time) SelectOutput {
	cfg := a.store.Current()
	hs := a.health.Snapshot()
	snap := a.buildSnapshot(cfg, hs)
	res := a.sched.Evaluate(scheduler.Request{SourceCountry: srcCountry, TargetCountry: tgtCountry}, snap)
	return SelectOutput{
		Status: res.Status, NodeID: res.NodeID, Relay: res.Relay, Reason: res.Reason,
		SourceCountry: res.SourceCountry, TargetCountry: res.TargetCountry,
		Scores: res.Scores, Duration: time.Since(start),
	}
}

func (a *App) recordSelection(out SelectOutput, requestID, sourceIP, targetIP string) {
	a.stats.RecordSelection(out.Status, out.NodeID, out.Reason, out.Duration)
	durMs := float64(out.Duration.Microseconds()) / 1000.0
	a.log.Debug("scheduler", "relay selection",
		"request_id", requestID,
		"source_ip", a.log.AnonymizeIP(sourceIP), "target_ip", a.log.AnonymizeIP(targetIP),
		"source_country", out.SourceCountry, "target_country", out.TargetCountry,
		"status", out.Status, "node_id", out.NodeID, "reason", out.Reason, "duration_ms", durMs)
	if out.Status != "ok" {
		a.log.LogThrottled("select_fallback_"+out.Reason, 5*time.Second, logging.LevelWarn, "scheduler",
			"relay selection returned fallback; hook will use official scheduling",
			map[string]any{"reason": out.Reason, "source_ip": a.log.AnonymizeIP(sourceIP), "target_ip": a.log.AnonymizeIP(targetIP)})
	}
}

// SimulateInput carries the inputs of a scheduling simulation (no side effects).
type SimulateInput struct {
	HasSourceIP   bool
	HasTargetIP   bool
	SourceIP      netip.Addr
	TargetIP      netip.Addr
	SourceCountry string
	TargetCountry string
}

// SideInfo describes how one location input was resolved.
type SideInfo struct {
	Country string `json:"country"`
	Lookup  string `json:"lookup_source"`
}

// SimulateOutput is the response of the scheduling test endpoint.
type SimulateOutput struct {
	Status         string                `json:"status"`
	NodeID         string                `json:"node_id,omitempty"`
	Relay          string                `json:"relay,omitempty"`
	Reason         string                `json:"reason"`
	Source         SideInfo              `json:"source"`
	Target         SideInfo              `json:"target"`
	Scores         []scheduler.NodeScore `json:"scores"`
	Weights        config.Weights        `json:"weights"`
	DurationMs     float64               `json:"duration_ms"`
	GeoIPAvailable bool                  `json:"geoip_available"`
}

// Simulate evaluates a scheduling test without recording statistics or production logs.
func (a *App) Simulate(in SimulateInput) SimulateOutput {
	start := time.Now()
	var src, tgt SideInfo
	if strings.TrimSpace(in.SourceCountry) != "" {
		src = SideInfo{Country: strings.ToUpper(strings.TrimSpace(in.SourceCountry)), Lookup: "input"}
	} else if in.HasSourceIP {
		c, l := a.geo.Lookup(in.SourceIP)
		src = SideInfo{Country: c, Lookup: l}
	} else {
		src = SideInfo{Lookup: "missing"}
	}
	if strings.TrimSpace(in.TargetCountry) != "" {
		tgt = SideInfo{Country: strings.ToUpper(strings.TrimSpace(in.TargetCountry)), Lookup: "input"}
	} else if in.HasTargetIP {
		c, l := a.geo.Lookup(in.TargetIP)
		tgt = SideInfo{Country: c, Lookup: l}
	} else {
		tgt = SideInfo{Lookup: "missing"}
	}
	cfg := a.store.Current()
	hs := a.health.Snapshot()
	snap := a.buildSnapshot(cfg, hs)
	res := a.sched.Evaluate(scheduler.Request{SourceCountry: src.Country, TargetCountry: tgt.Country}, snap)
	scores := res.Scores
	if scores == nil {
		scores = []scheduler.NodeScore{}
	}
	return SimulateOutput{
		Status: res.Status, NodeID: res.NodeID, Relay: res.Relay, Reason: res.Reason,
		Source: src, Target: tgt, Scores: scores, Weights: cfg.Scheduler.Weights,
		DurationMs:     float64(time.Since(start).Microseconds()) / 1000.0,
		GeoIPAvailable: a.geo.Status().Available,
	}
}

// NodeView is the API representation of a node including live status.
type NodeView struct {
	node.Node
	Port                 int        `json:"port"`
	Default              bool       `json:"default"`
	Status               string     `json:"status"`
	LatencyMs            float64    `json:"latency_ms"`
	LastCheck            *time.Time `json:"last_check"`
	LastOnline           *time.Time `json:"last_online"`
	LastChange           *time.Time `json:"last_change"`
	ConsecutiveFailures  int        `json:"consecutive_failures"`
	ConsecutiveSuccesses int        `json:"consecutive_successes"`
	LastError            string     `json:"last_error,omitempty"`
	SelectedCount        uint64     `json:"selected_count"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// NodeViews returns all configured nodes with live health and stats.
func (a *App) NodeViews() []NodeView {
	cfg := a.store.Current()
	hs := a.health.Snapshot()
	out := make([]NodeView, 0, len(cfg.Nodes))
	for _, n := range cfg.Nodes {
		out = append(out, a.nodeView(cfg, n, hs[n.ID]))
	}
	return out
}

// NodeView returns one node view.
func (a *App) NodeView(id string) (NodeView, bool) {
	cfg := a.store.Current()
	for _, n := range cfg.Nodes {
		if n.ID == id {
			h, _ := a.health.Get(id)
			return a.nodeView(cfg, n, h), true
		}
	}
	return NodeView{}, false
}

func (a *App) nodeView(cfg *config.Config, n node.Node, h health.State) NodeView {
	_, port := n.HostPort()
	if h.Status == "" {
		h.Status = health.StatusUnknown
	}
	return NodeView{
		Node: n, Port: port, Default: cfg.Scheduler.DefaultNode == n.ID,
		Status:    health.EffectiveStatus(n.Enabled, n.Maintenance, h.Status),
		LatencyMs: h.LatencyMs,
		LastCheck: timePtr(h.LastCheck), LastOnline: timePtr(h.LastOnline), LastChange: timePtr(h.LastChange),
		ConsecutiveFailures: h.ConsecutiveFailures, ConsecutiveSuccesses: h.ConsecutiveSuccesses,
		LastError: h.LastError, SelectedCount: a.stats.NodeSelectedCount(n.ID),
	}
}

// VersionsInfo is returned by /api/v1/version.
type VersionsInfo struct {
	Manager             version.Info `json:"manager"`
	HookVersion         string       `json:"hook_version,omitempty"`
	OverlayVersion      string       `json:"overlay_version,omitempty"`
	HookAPIVersion      string       `json:"hook_api_version,omitempty"`
	HBBSVersion         string       `json:"hbbs_version,omitempty"`
	HBBSTag             string       `json:"hbbs_tag,omitempty"`
	HBBSCommit          string       `json:"hbbs_commit,omitempty"`
	HBBSBuiltAt         string       `json:"hbbs_built_at,omitempty"`
	HBBSBinarySHA256    string       `json:"hbbs_binary_sha256,omitempty"`
	BuiltAt             string       `json:"built_at,omitempty"`
	CompatibilityStatus string       `json:"compatibility_status"`
	VersionsFile        string       `json:"versions_file,omitempty"`
	HookEnabled         bool         `json:"hook_enabled"`
}

type versionsFileContent struct {
	HookVersion         string `json:"hook_version"`
	OverlayVersion      string `json:"overlay_version"`
	HookAPIVersion      string `json:"hook_api_version"`
	HBBSVersion         string `json:"hbbs_version"`
	HBBSTag             string `json:"hbbs_tag"`
	HBBSCommit          string `json:"hbbs_commit"`
	HBBSBuiltAt         string `json:"hbbs_built_at"`
	HBBSBinarySHA256    string `json:"hbbs_binary_sha256"`
	BuiltAt             string `json:"built_at"`
	CompatibilityStatus string `json:"compatibility_status"`
}

// Versions returns version and compatibility information from build info + optional
// versions manifest file written by the build/install scripts.
func (a *App) Versions() VersionsInfo {
	info := VersionsInfo{
		Manager: version.Get(), CompatibilityStatus: "unknown", VersionsFile: a.versionsFile,
		HookAPIVersion: version.APIVersion,
	}
	cfg := a.store.Current()
	info.HookEnabled = cfg.Hook.Fallback == "official"
	data, err := os.ReadFile(a.versionsFile)
	if err != nil {
		return info
	}
	var vf versionsFileContent
	if json.Unmarshal(data, &vf) != nil {
		return info
	}
	info.HookVersion = vf.HookVersion
	info.OverlayVersion = vf.OverlayVersion
	if vf.HookAPIVersion != "" {
		info.HookAPIVersion = vf.HookAPIVersion
	}
	info.HBBSVersion = vf.HBBSVersion
	info.HBBSTag = vf.HBBSTag
	info.HBBSCommit = vf.HBBSCommit
	info.HBBSBuiltAt = vf.HBBSBuiltAt
	info.HBBSBinarySHA256 = vf.HBBSBinarySHA256
	info.BuiltAt = vf.BuiltAt
	if vf.CompatibilityStatus != "" {
		info.CompatibilityStatus = vf.CompatibilityStatus
	}
	return info
}

// ConfigStatus summarizes the configuration store state.
type ConfigStatus struct {
	Path            string     `json:"path"`
	Revision        string     `json:"revision"`
	LoadedAt        *time.Time `json:"loaded_at"`
	LastReloadError string     `json:"last_reload_error,omitempty"`
}

// ConfigStatus returns the config store status.
func (a *App) ConfigStatus() ConfigStatus {
	cs := ConfigStatus{Path: a.store.Path(), Revision: a.store.Revision(), LoadedAt: timePtr(a.store.LoadedAt()), LastReloadError: a.store.LastReloadError()}
	return cs
}

// NodeSummary aggregates node counts by status.
type NodeSummary struct {
	Total       int    `json:"total"`
	Online      int    `json:"online"`
	Degraded    int    `json:"degraded"`
	Offline     int    `json:"offline"`
	Disabled    int    `json:"disabled"`
	Maintenance int    `json:"maintenance"`
	Unknown     int    `json:"unknown"`
	Backup      int    `json:"backup"`
	DefaultNode string `json:"default_node"`
}

// SchedulerSummary describes the active scheduler configuration.
type SchedulerSummary struct {
	Strategy    string         `json:"strategy"`
	Weights     config.Weights `json:"weights"`
	DefaultNode string         `json:"default_node"`
	RuleCount   int            `json:"rule_count"`
}

// LoggingSummary reports log sink health.
type LoggingSummary struct {
	File           string `json:"file"`
	DroppedWrites  uint64 `json:"dropped_writes"`
	LastWriteError string `json:"last_write_error,omitempty"`
	ActiveFileSize int64  `json:"active_file_size_bytes"`
}

// StatusResponse is the /api/v1/status payload.
type StatusResponse struct {
	Status        string           `json:"status"`
	UptimeSeconds int64            `json:"uptime_seconds"`
	Manager       version.Info     `json:"manager"`
	APIVersion    string           `json:"api_version"`
	Config        ConfigStatus     `json:"config"`
	Nodes         NodeSummary      `json:"nodes"`
	Scheduler     SchedulerSummary `json:"scheduler"`
	Select        metrics.Snapshot `json:"select"`
	Health        health.Stats     `json:"health"`
	GeoIP         geoip.Status     `json:"geoip"`
	Version       VersionsInfo     `json:"version"`
	Logging       LoggingSummary   `json:"logging"`
	Process       ProcessInfo      `json:"process"`
}

// ProcessInfo reports the manager process resource usage.
type ProcessInfo struct {
	RSSBytes   int64   `json:"rss_bytes"`
	RSSMB      float64 `json:"rss_mb"`
	CPUSeconds float64 `json:"cpu_seconds"`
	Goroutines int     `json:"goroutines"`
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// Status assembles the full system status.
func (a *App) Status() StatusResponse {
	cfg := a.store.Current()
	views := a.NodeViews()
	summary := NodeSummary{Total: len(views), DefaultNode: cfg.Scheduler.DefaultNode}
	for _, v := range views {
		switch v.Status {
		case "online":
			summary.Online++
		case "degraded":
			summary.Degraded++
		case "offline":
			summary.Offline++
		case "disabled":
			summary.Disabled++
		case "maintenance":
			summary.Maintenance++
		default:
			summary.Unknown++
		}
		if v.Backup {
			summary.Backup++
		}
	}
	dropped, lastErr, size := a.log.LogFileStats()
	ps := procstats.Read()
	geo := a.geo.Status()
	status := "ok"
	if !geo.Available && len(cfg.Nodes) > 0 {
		// Still fully operational with the default regional strategy.
		status = "ok"
	}
	return StatusResponse{
		Status: status, UptimeSeconds: int64(a.Uptime().Seconds()),
		Manager: version.Get(), APIVersion: version.APIVersion,
		Config: a.ConfigStatus(), Nodes: summary,
		Scheduler: SchedulerSummary{Strategy: cfg.Scheduler.Strategy, Weights: cfg.Scheduler.Weights, DefaultNode: cfg.Scheduler.DefaultNode, RuleCount: len(cfg.Scheduler.Rules)},
		Select:    a.stats.Snapshot(), Health: a.health.Stats(), GeoIP: geo,
		Version: a.Versions(),
		Logging: LoggingSummary{File: cfg.Logging.File, DroppedWrites: dropped, LastWriteError: lastErr, ActiveFileSize: size},
		Process: ProcessInfo{
			RSSBytes: ps.RSSBytes, RSSMB: round2(ps.RSSMB), CPUSeconds: ps.CPUSeconds, Goroutines: runtime.NumGoroutine(),
		},
	}
}
