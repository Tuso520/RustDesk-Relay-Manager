// Package config defines the Relay Manager YAML configuration, validation, defaults,
// migration and an atomic, hot-reloadable file store with optimistic concurrency control.
package config

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/node"
)

// CurrentVersion is the newest config schema version understood by this build.
const CurrentVersion = 1

// Config is the single YAML master configuration of the Relay Manager.
type Config struct {
	Version      int                       `yaml:"version" json:"version"`
	Server       ServerConfig              `yaml:"server" json:"server"`
	Hook         HookConfig                `yaml:"hook" json:"hook"`
	Health       HealthConfig              `yaml:"health" json:"health"`
	GeoIP        GeoIPConfig               `yaml:"geoip" json:"geoip"`
	Scheduler    SchedulerConfig           `yaml:"scheduler" json:"scheduler"`
	Nodes        []node.Node               `yaml:"nodes" json:"nodes"`
	RegionalCost map[string]map[string]int `yaml:"regional_cost" json:"regional_cost"`
	Logging      LoggingConfig             `yaml:"logging" json:"logging"`
	Admin        AdminConfig               `yaml:"admin,omitempty" json:"admin,omitempty"`
}

// ServerConfig controls the local HTTP API listener.
type ServerConfig struct {
	Enabled        bool     `yaml:"enabled" json:"enabled"`
	Listen         string   `yaml:"listen" json:"listen"`
	LogLevel       string   `yaml:"log_level" json:"log_level"`
	AllowedSources []string `yaml:"allowed_sources,omitempty" json:"allowed_sources,omitempty"`
	HookTokenFile  string   `yaml:"hook_token_file,omitempty" json:"hook_token_file,omitempty"`
}

type serverAlias struct {
	Enabled        *bool    `yaml:"enabled"`
	Listen         string   `yaml:"listen"`
	LogLevel       string   `yaml:"log_level"`
	AllowedSources []string `yaml:"allowed_sources"`
	HookTokenFile  string   `yaml:"hook_token_file"`
}

var serverKeys = map[string]bool{"enabled": true, "listen": true, "log_level": true, "allowed_sources": true, "hook_token_file": true}

func (s *ServerConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := checkMappingKeys(value, serverKeys, "server"); err != nil {
		return err
	}
	var a serverAlias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*s = ServerConfig{Enabled: true, Listen: a.Listen, LogLevel: a.LogLevel, AllowedSources: a.AllowedSources, HookTokenFile: a.HookTokenFile}
	if a.Enabled != nil {
		s.Enabled = *a.Enabled
	}
	return nil
}

// HookConfig documents the contract between the Rust hook and the manager.
// The hook itself is configured through RRM_HOOK_* environment variables generated from this section.
type HookConfig struct {
	TimeoutMs    int    `yaml:"timeout_ms" json:"timeout_ms"`
	MaxTimeoutMs int    `yaml:"max_timeout_ms" json:"max_timeout_ms"`
	Fallback     string `yaml:"fallback" json:"fallback"`
}

// HealthConfig controls relay node health probing.
type HealthConfig struct {
	IntervalSeconds       int      `yaml:"interval_seconds" json:"interval_seconds"`
	TimeoutMs             int      `yaml:"timeout_ms" json:"timeout_ms"`
	FailureThreshold      int      `yaml:"failure_threshold" json:"failure_threshold"`
	RecoveryThreshold     int      `yaml:"recovery_threshold" json:"recovery_threshold"`
	DegradedAfterFailures int      `yaml:"degraded_after_failures" json:"degraded_after_failures"`
	DegradedLatencyMs     int      `yaml:"degraded_latency_ms" json:"degraded_latency_ms"`
	MaxConcurrency        int      `yaml:"max_concurrency" json:"max_concurrency"`
	AllowLinkLocal        bool     `yaml:"allow_link_local,omitempty" json:"allow_link_local"`
	DenyCIDRs             []string `yaml:"deny_cidrs,omitempty" json:"deny_cidrs,omitempty"`
}

// GeoOverride maps an IP prefix to a country before consulting the GeoIP database.
type GeoOverride struct {
	CIDR    string `yaml:"cidr" json:"cidr"`
	Country string `yaml:"country" json:"country"`
}

// GeoIPConfig configures the local MMDB database, caching, overrides and updates.
type GeoIPConfig struct {
	Database             string        `yaml:"database" json:"database"`
	AutoUpdate           bool          `yaml:"auto_update" json:"auto_update"`
	CacheTTLSeconds      int           `yaml:"cache_ttl_seconds" json:"cache_ttl_seconds"`
	CacheSize            int           `yaml:"cache_size" json:"cache_size"`
	UpdateURL            string        `yaml:"update_url,omitempty" json:"update_url,omitempty"`
	UpdateIntervalHours  int           `yaml:"update_interval_hours" json:"update_interval_hours"`
	UpdateTimeoutSeconds int           `yaml:"update_timeout_seconds" json:"update_timeout_seconds"`
	Overrides            []GeoOverride `yaml:"overrides,omitempty" json:"overrides,omitempty"`
}

type geoIPAlias struct {
	Database             string        `yaml:"database"`
	AutoUpdate           *bool         `yaml:"auto_update"`
	CacheTTLSeconds      int           `yaml:"cache_ttl_seconds"`
	CacheSize            int           `yaml:"cache_size"`
	UpdateURL            string        `yaml:"update_url"`
	UpdateIntervalHours  int           `yaml:"update_interval_hours"`
	UpdateTimeoutSeconds int           `yaml:"update_timeout_seconds"`
	Overrides            []GeoOverride `yaml:"overrides"`
}

var geoIPKeys = map[string]bool{
	"database": true, "auto_update": true, "cache_ttl_seconds": true, "cache_size": true,
	"update_url": true, "update_interval_hours": true, "update_timeout_seconds": true, "overrides": true,
}

func (g *GeoIPConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := checkMappingKeys(value, geoIPKeys, "geoip"); err != nil {
		return err
	}
	var a geoIPAlias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*g = GeoIPConfig{
		Database: a.Database, AutoUpdate: true, CacheTTLSeconds: a.CacheTTLSeconds, CacheSize: a.CacheSize,
		UpdateURL: a.UpdateURL, UpdateIntervalHours: a.UpdateIntervalHours, UpdateTimeoutSeconds: a.UpdateTimeoutSeconds,
		Overrides: a.Overrides,
	}
	if a.AutoUpdate != nil {
		g.AutoUpdate = *a.AutoUpdate
	}
	return nil
}

// Weights are the scheduler score weights (normalized over their sum).
type Weights struct {
	Geography  int `yaml:"geography" json:"geography"`
	Health     int `yaml:"health" json:"health"`
	NodeWeight int `yaml:"node_weight" json:"node_weight"`
}

// Sum returns the total of all weights.
func (w Weights) Sum() int { return w.Geography + w.Health + w.NodeWeight }

// Rule is a custom routing rule evaluated before/along the weighted score.
type Rule struct {
	Name          string `yaml:"name" json:"name"`
	SourceCountry string `yaml:"source_country,omitempty" json:"source_country,omitempty"`
	TargetCountry string `yaml:"target_country,omitempty" json:"target_country,omitempty"`
	NodeID        string `yaml:"node_id" json:"node_id"`
	Mode          string `yaml:"mode" json:"mode"` // force | prefer
	Cost          *int   `yaml:"cost,omitempty" json:"cost,omitempty"`
}

// SchedulerConfig configures relay selection.
type SchedulerConfig struct {
	Strategy           string  `yaml:"strategy" json:"strategy"`
	DefaultNode        string  `yaml:"default_node" json:"default_node"`
	Weights            Weights `yaml:"weights" json:"weights"`
	DefaultRegionCost  int     `yaml:"default_region_cost" json:"default_region_cost"`
	SameCountryCost    int     `yaml:"same_country_cost" json:"same_country_cost"`
	SameRegionCost     int     `yaml:"same_region_cost" json:"same_region_cost"`
	UnknownCountryCost int     `yaml:"unknown_country_cost" json:"unknown_country_cost"`
	Rules              []Rule  `yaml:"rules,omitempty" json:"rules,omitempty"`
}

// LoggingConfig controls structured logging, rotation and anonymization.
type LoggingConfig struct {
	File           string `yaml:"file,omitempty" json:"file,omitempty"`
	RetentionDays  int    `yaml:"retention_days" json:"retention_days"`
	MaxTotalSizeMB int    `yaml:"max_total_size_mb" json:"max_total_size_mb"`
	MaxFileSizeMB  int    `yaml:"max_file_size_mb" json:"max_file_size_mb"`
	AnonymizeIP    bool   `yaml:"anonymize_ip" json:"anonymize_ip"`
	MemoryEntries  int    `yaml:"memory_entries,omitempty" json:"memory_entries,omitempty"`
}

type loggingAlias struct {
	File           string `yaml:"file"`
	RetentionDays  int    `yaml:"retention_days"`
	MaxTotalSizeMB int    `yaml:"max_total_size_mb"`
	MaxFileSizeMB  int    `yaml:"max_file_size_mb"`
	AnonymizeIP    *bool  `yaml:"anonymize_ip"`
	MemoryEntries  int    `yaml:"memory_entries"`
}

var loggingKeys = map[string]bool{
	"file": true, "retention_days": true, "max_total_size_mb": true, "max_file_size_mb": true,
	"anonymize_ip": true, "memory_entries": true,
}

func (l *LoggingConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := checkMappingKeys(value, loggingKeys, "logging"); err != nil {
		return err
	}
	var a loggingAlias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*l = LoggingConfig{
		File: a.File, RetentionDays: a.RetentionDays, MaxTotalSizeMB: a.MaxTotalSizeMB,
		MaxFileSizeMB: a.MaxFileSizeMB, AnonymizeIP: true, MemoryEntries: a.MemoryEntries,
	}
	if a.AnonymizeIP != nil {
		l.AnonymizeIP = *a.AnonymizeIP
	}
	return nil
}

// AdminConfig stores the admin credential hash. It is never returned by the API.
type AdminConfig struct {
	PasswordHash      string `yaml:"password_hash,omitempty" json:"-"`
	SessionTTLMinutes int    `yaml:"session_ttl_minutes,omitempty" json:"session_ttl_minutes"`
}

func checkMappingKeys(value *yaml.Node, allowed map[string]bool, typeName string) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("%s section must be a mapping", typeName)
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		if !allowed[key] {
			return fmt.Errorf("line %d: unknown field %q in %s", value.Content[i].Line, key, typeName)
		}
	}
	return nil
}

// Default returns a fully populated default configuration.
func Default() *Config {
	c := &Config{
		Version: CurrentVersion,
		Server:  ServerConfig{Enabled: true, Listen: "127.0.0.1:18080", LogLevel: "info"},
		Hook:    HookConfig{TimeoutMs: 30, MaxTimeoutMs: 50, Fallback: "official"},
		Health: HealthConfig{
			IntervalSeconds: 5, TimeoutMs: 2000, FailureThreshold: 3, RecoveryThreshold: 2,
			DegradedAfterFailures: 1, DegradedLatencyMs: 500, MaxConcurrency: 16,
		},
		GeoIP: GeoIPConfig{
			Database: "./data/GeoLite2-Country.mmdb", AutoUpdate: true, CacheTTLSeconds: 3600, CacheSize: 4096,
			UpdateIntervalHours: 24, UpdateTimeoutSeconds: 120,
		},
		Scheduler: SchedulerConfig{
			Strategy: "geo_weighted", Weights: Weights{Geography: 70, Health: 20, NodeWeight: 10},
			DefaultRegionCost: 50, SameCountryCost: 5, SameRegionCost: 25, UnknownCountryCost: 50,
		},
		RegionalCost: map[string]map[string]int{},
		Logging: LoggingConfig{
			File: "./data/logs/relay-manager.log", RetentionDays: 7, MaxTotalSizeMB: 100, MaxFileSizeMB: 10,
			AnonymizeIP: true, MemoryEntries: 500,
		},
		Admin: AdminConfig{SessionTTLMinutes: 720},
	}
	return c
}

// Normalize fills zero values with defaults and canonicalizes enumerations and keys.
func (c *Config) Normalize() {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}
	// Server
	c.Server.Listen = strings.TrimSpace(c.Server.Listen)
	if c.Server.Listen == "" {
		c.Server.Listen = "127.0.0.1:18080"
	}
	c.Server.LogLevel = strings.ToLower(strings.TrimSpace(c.Server.LogLevel))
	if c.Server.LogLevel == "" {
		c.Server.LogLevel = "info"
	}
	if len(c.Server.AllowedSources) > 0 {
		for i, s := range c.Server.AllowedSources {
			c.Server.AllowedSources[i] = strings.TrimSpace(s)
		}
	}
	// Hook
	if c.Hook.TimeoutMs == 0 {
		c.Hook.TimeoutMs = 30
	}
	if c.Hook.MaxTimeoutMs == 0 {
		c.Hook.MaxTimeoutMs = 50
	}
	if c.Hook.Fallback == "" {
		c.Hook.Fallback = "official"
	}
	// Health
	if c.Health.IntervalSeconds == 0 {
		c.Health.IntervalSeconds = 5
	}
	if c.Health.TimeoutMs == 0 {
		c.Health.TimeoutMs = 2000
	}
	if c.Health.FailureThreshold == 0 {
		c.Health.FailureThreshold = 3
	}
	if c.Health.RecoveryThreshold == 0 {
		c.Health.RecoveryThreshold = 2
	}
	if c.Health.DegradedAfterFailures == 0 {
		c.Health.DegradedAfterFailures = 1
	}
	if c.Health.DegradedLatencyMs == 0 {
		c.Health.DegradedLatencyMs = 500
	}
	if c.Health.MaxConcurrency == 0 {
		c.Health.MaxConcurrency = 16
	}
	// GeoIP
	if c.GeoIP.Database == "" {
		c.GeoIP.Database = "./data/GeoLite2-Country.mmdb"
	}
	if c.GeoIP.CacheTTLSeconds == 0 {
		c.GeoIP.CacheTTLSeconds = 3600
	}
	if c.GeoIP.CacheSize == 0 {
		c.GeoIP.CacheSize = 4096
	}
	if c.GeoIP.UpdateIntervalHours == 0 {
		c.GeoIP.UpdateIntervalHours = 24
	}
	if c.GeoIP.UpdateTimeoutSeconds == 0 {
		c.GeoIP.UpdateTimeoutSeconds = 120
	}
	for i := range c.GeoIP.Overrides {
		c.GeoIP.Overrides[i].Country = strings.ToUpper(strings.TrimSpace(c.GeoIP.Overrides[i].Country))
		c.GeoIP.Overrides[i].CIDR = strings.TrimSpace(c.GeoIP.Overrides[i].CIDR)
	}
	// Scheduler
	c.Scheduler.Strategy = strings.ToLower(strings.TrimSpace(c.Scheduler.Strategy))
	if c.Scheduler.Strategy == "" {
		c.Scheduler.Strategy = "geo_weighted"
	}
	c.Scheduler.DefaultNode = strings.TrimSpace(c.Scheduler.DefaultNode)
	if c.Scheduler.Weights.Sum() == 0 {
		c.Scheduler.Weights = Weights{Geography: 70, Health: 20, NodeWeight: 10}
	}
	if c.Scheduler.DefaultRegionCost == 0 {
		c.Scheduler.DefaultRegionCost = 50
	}
	if c.Scheduler.SameCountryCost == 0 {
		c.Scheduler.SameCountryCost = 5
	}
	if c.Scheduler.SameRegionCost == 0 {
		c.Scheduler.SameRegionCost = 25
	}
	if c.Scheduler.UnknownCountryCost == 0 {
		c.Scheduler.UnknownCountryCost = 50
	}
	for i := range c.Scheduler.Rules {
		r := &c.Scheduler.Rules[i]
		r.Name = strings.TrimSpace(r.Name)
		r.Mode = strings.ToLower(strings.TrimSpace(r.Mode))
		r.SourceCountry = strings.ToUpper(strings.TrimSpace(r.SourceCountry))
		r.TargetCountry = strings.ToUpper(strings.TrimSpace(r.TargetCountry))
		r.NodeID = strings.TrimSpace(r.NodeID)
	}
	// Nodes
	for i := range c.Nodes {
		c.Nodes[i].Country = strings.ToUpper(strings.TrimSpace(c.Nodes[i].Country))
		c.Nodes[i].Region = strings.ToUpper(strings.TrimSpace(c.Nodes[i].Region))
	}
	if c.Nodes == nil {
		c.Nodes = []node.Node{}
	}
	// Regional cost canonicalization
	norm := make(map[string]map[string]int, len(c.RegionalCost))
	for country, row := range c.RegionalCost {
		ck := strings.ToUpper(strings.TrimSpace(country))
		if ck == "" {
			continue
		}
		nr := make(map[string]int, len(row))
		for id, v := range row {
			nr[strings.TrimSpace(id)] = v
		}
		norm[ck] = nr
	}
	c.RegionalCost = norm
	// Logging
	if c.Logging.File == "" {
		c.Logging.File = "./data/logs/relay-manager.log"
	}
	if c.Logging.RetentionDays == 0 {
		c.Logging.RetentionDays = 7
	}
	if c.Logging.MaxTotalSizeMB == 0 {
		c.Logging.MaxTotalSizeMB = 100
	}
	if c.Logging.MaxFileSizeMB == 0 {
		c.Logging.MaxFileSizeMB = 10
	}
	if c.Logging.MemoryEntries == 0 {
		c.Logging.MemoryEntries = 500
	}
	// Admin
	if c.Admin.SessionTTLMinutes == 0 {
		c.Admin.SessionTTLMinutes = 720
	}
}

// Validate checks the full configuration and returns the first problem found.
func (c *Config) Validate() error {
	if c.Version != CurrentVersion {
		return fmt.Errorf("unsupported config version %d (this build supports version %d)", c.Version, CurrentVersion)
	}
	// server
	if err := validateListen(c.Server.Listen); err != nil {
		return fmt.Errorf("server.listen: %w", err)
	}
	if _, err := logging.ParseLevel(c.Server.LogLevel); err != nil {
		return fmt.Errorf("server.log_level: %w", err)
	}
	for _, s := range c.Server.AllowedSources {
		if _, err := netip.ParsePrefix(s); err != nil {
			return fmt.Errorf("server.allowed_sources: invalid CIDR %q", s)
		}
	}
	// hook
	if c.Hook.TimeoutMs < 1 || c.Hook.MaxTimeoutMs < 10 || c.Hook.MaxTimeoutMs > 1000 {
		return fmt.Errorf("hook: timeout_ms must be >= 1 and max_timeout_ms must be within 10-1000")
	}
	if c.Hook.TimeoutMs > c.Hook.MaxTimeoutMs {
		return fmt.Errorf("hook: timeout_ms (%d) must not exceed max_timeout_ms (%d)", c.Hook.TimeoutMs, c.Hook.MaxTimeoutMs)
	}
	if c.Hook.Fallback != "official" {
		return fmt.Errorf("hook.fallback: only \"official\" is supported")
	}
	// health
	h := c.Health
	if h.IntervalSeconds < 1 || h.IntervalSeconds > 300 {
		return fmt.Errorf("health.interval_seconds must be within 1-300")
	}
	if h.TimeoutMs < 50 || h.TimeoutMs > 30000 {
		return fmt.Errorf("health.timeout_ms must be within 50-30000")
	}
	if h.TimeoutMs >= h.IntervalSeconds*1000 {
		return fmt.Errorf("health.timeout_ms (%d) must be smaller than interval_seconds*1000 (%d)", h.TimeoutMs, h.IntervalSeconds*1000)
	}
	if h.FailureThreshold < 1 || h.FailureThreshold > 50 {
		return fmt.Errorf("health.failure_threshold must be within 1-50")
	}
	if h.RecoveryThreshold < 1 || h.RecoveryThreshold > 50 {
		return fmt.Errorf("health.recovery_threshold must be within 1-50")
	}
	if h.DegradedAfterFailures < 1 || h.DegradedAfterFailures > h.FailureThreshold {
		return fmt.Errorf("health.degraded_after_failures must be within 1..failure_threshold")
	}
	if h.DegradedLatencyMs < 0 || h.DegradedLatencyMs > 60000 {
		return fmt.Errorf("health.degraded_latency_ms must be within 0-60000")
	}
	if h.MaxConcurrency < 1 || h.MaxConcurrency > 256 {
		return fmt.Errorf("health.max_concurrency must be within 1-256")
	}
	for _, cidr := range h.DenyCIDRs {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			return fmt.Errorf("health.deny_cidrs: invalid CIDR %q", cidr)
		}
	}
	// geoip
	if c.GeoIP.CacheTTLSeconds < 1 || c.GeoIP.CacheTTLSeconds > 86400*30 {
		return fmt.Errorf("geoip.cache_ttl_seconds must be within 1-%d", 86400*30)
	}
	if c.GeoIP.CacheSize < 1 || c.GeoIP.CacheSize > 65536 {
		return fmt.Errorf("geoip.cache_size must be within 1-65536")
	}
	if c.GeoIP.UpdateIntervalHours < 1 || c.GeoIP.UpdateIntervalHours > 720 {
		return fmt.Errorf("geoip.update_interval_hours must be within 1-720")
	}
	if c.GeoIP.UpdateTimeoutSeconds < 5 || c.GeoIP.UpdateTimeoutSeconds > 3600 {
		return fmt.Errorf("geoip.update_timeout_seconds must be within 5-3600")
	}
	if c.GeoIP.UpdateURL != "" && !strings.HasPrefix(c.GeoIP.UpdateURL, "https://") && !strings.HasPrefix(c.GeoIP.UpdateURL, "http://") {
		return fmt.Errorf("geoip.update_url must start with http:// or https://")
	}
	for _, o := range c.GeoIP.Overrides {
		if _, err := netip.ParsePrefix(o.CIDR); err != nil {
			return fmt.Errorf("geoip.overrides: invalid CIDR %q", o.CIDR)
		}
		if len(o.Country) != 2 || o.Country[0] < 'A' || o.Country[0] > 'Z' || o.Country[1] < 'A' || o.Country[1] > 'Z' {
			return fmt.Errorf("geoip.overrides: invalid country %q for %s", o.Country, o.CIDR)
		}
	}
	// nodes
	ids := make(map[string]bool, len(c.Nodes))
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if err := n.Validate(); err != nil {
			return err
		}
		if ids[n.ID] {
			return fmt.Errorf("duplicate node id %q", n.ID)
		}
		ids[n.ID] = true
	}
	// scheduler
	if c.Scheduler.Strategy != "geo_weighted" {
		return fmt.Errorf("scheduler.strategy: unsupported strategy %q (only \"geo_weighted\")", c.Scheduler.Strategy)
	}
	if c.Scheduler.Weights.Geography < 0 || c.Scheduler.Weights.Health < 0 || c.Scheduler.Weights.NodeWeight < 0 {
		return fmt.Errorf("scheduler.weights must be non-negative")
	}
	if c.Scheduler.Weights.Sum() <= 0 {
		return fmt.Errorf("scheduler.weights sum must be positive")
	}
	for name, v := range map[string]int{
		"default_region_cost":  c.Scheduler.DefaultRegionCost,
		"same_country_cost":    c.Scheduler.SameCountryCost,
		"same_region_cost":     c.Scheduler.SameRegionCost,
		"unknown_country_cost": c.Scheduler.UnknownCountryCost,
	} {
		if v < 1 || v > 100 {
			return fmt.Errorf("scheduler.%s must be within 1-100", name)
		}
	}
	if c.Scheduler.DefaultNode != "" && !ids[c.Scheduler.DefaultNode] {
		return fmt.Errorf("scheduler.default_node %q does not match any node", c.Scheduler.DefaultNode)
	}
	ruleNames := map[string]bool{}
	for _, r := range c.Scheduler.Rules {
		if r.Name == "" {
			return fmt.Errorf("scheduler.rules: rule name is required")
		}
		if ruleNames[r.Name] {
			return fmt.Errorf("scheduler.rules: duplicate rule name %q", r.Name)
		}
		ruleNames[r.Name] = true
		if r.Mode != "force" && r.Mode != "prefer" {
			return fmt.Errorf("scheduler.rules[%s]: mode must be force or prefer", r.Name)
		}
		if !ids[r.NodeID] {
			return fmt.Errorf("scheduler.rules[%s]: node_id %q does not match any node", r.Name, r.NodeID)
		}
		if err := validateCountryMatcher(r.SourceCountry); err != nil {
			return fmt.Errorf("scheduler.rules[%s].source_country: %w", r.Name, err)
		}
		if err := validateCountryMatcher(r.TargetCountry); err != nil {
			return fmt.Errorf("scheduler.rules[%s].target_country: %w", r.Name, err)
		}
		if r.Mode == "prefer" && r.Cost != nil && (*r.Cost < 0 || *r.Cost > 100) {
			return fmt.Errorf("scheduler.rules[%s].cost must be within 0-100", r.Name)
		}
	}
	// regional cost
	for country, row := range c.RegionalCost {
		if country != "*" && (len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z') {
			return fmt.Errorf("regional_cost: invalid country key %q (want ISO alpha-2 or \"*\")", country)
		}
		for id, v := range row {
			if !ids[id] {
				return fmt.Errorf("regional_cost[%s]: unknown node id %q", country, id)
			}
			if v < 0 || v > 100 {
				return fmt.Errorf("regional_cost[%s][%s]: value %d out of range 0-100", country, id, v)
			}
		}
	}
	// logging
	if c.Logging.RetentionDays < 1 || c.Logging.RetentionDays > 365 {
		return fmt.Errorf("logging.retention_days must be within 1-365")
	}
	if c.Logging.MaxTotalSizeMB < 1 || c.Logging.MaxTotalSizeMB > 10240 {
		return fmt.Errorf("logging.max_total_size_mb must be within 1-10240")
	}
	if c.Logging.MaxFileSizeMB < 1 || c.Logging.MaxFileSizeMB > c.Logging.MaxTotalSizeMB {
		return fmt.Errorf("logging.max_file_size_mb must be within 1..max_total_size_mb")
	}
	if c.Logging.MemoryEntries < 0 || c.Logging.MemoryEntries > 10000 {
		return fmt.Errorf("logging.memory_entries must be within 0-10000")
	}
	// admin
	if c.Admin.SessionTTLMinutes < 1 || c.Admin.SessionTTLMinutes > 43200 {
		return fmt.Errorf("admin.session_ttl_minutes must be within 1-43200")
	}
	if c.Admin.PasswordHash != "" && !looksLikeBcrypt(c.Admin.PasswordHash) {
		return fmt.Errorf("admin.password_hash is not a valid bcrypt hash")
	}
	return nil
}

func validateListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid listen address %q (want host:port)", listen)
	}
	if p, err := net.LookupPort("tcp", port); err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("invalid listen port %q", port)
	}
	if host == "" || host == "localhost" {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("listen host %q must be an IP literal or localhost", host)
	}
	if !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() {
		return fmt.Errorf("listen host %s is a public address; refusing to expose the API publicly", host)
	}
	return nil
}

func validateCountryMatcher(s string) error {
	if s == "" || s == "*" {
		return nil
	}
	if len(s) != 2 || s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return fmt.Errorf("invalid country code %q", s)
	}
	return nil
}

func looksLikeBcrypt(s string) bool {
	if len(s) != 60 {
		return false
	}
	return strings.HasPrefix(s, "$2a$") || strings.HasPrefix(s, "$2b$") || strings.HasPrefix(s, "$2y$")
}

// Clone returns a deep copy of the configuration.
func (c *Config) Clone() *Config {
	data, err := yaml.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("config clone marshal: %v", err))
	}
	// Custom unmarshalers are applied; defaults resolve to identical values.
	var out Config
	if err := yaml.Unmarshal(data, &out); err != nil {
		panic(fmt.Sprintf("config clone unmarshal: %v", err))
	}
	return &out
}

// Sanitized returns a copy safe to expose through the API: secrets are stripped.
func (c *Config) Sanitized() *Config {
	cp := c.Clone()
	cp.Admin.PasswordHash = ""
	return cp
}
