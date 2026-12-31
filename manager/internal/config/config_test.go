package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func examplePath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../../config/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExampleConfigParses(t *testing.T) {
	data, err := os.ReadFile(examplePath(t))
	if err != nil {
		t.Fatalf("read example config: %v", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		t.Fatalf("example config invalid: %v", err)
	}
	if cfg.Version != 1 || len(cfg.Nodes) != 2 || cfg.Scheduler.DefaultNode != "sg-01" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if cfg.Nodes[0].Address != "rust-sg.mq1.cn:21117" || cfg.Nodes[0].Weight != 100 || !cfg.Nodes[0].Enabled {
		t.Fatalf("node 0 mismatch: %+v", cfg.Nodes[0])
	}
	if cfg.RegionalCost["TH"]["my-01"] != 20 || cfg.Hook.TimeoutMs != 30 {
		t.Fatalf("unexpected values: %+v", cfg)
	}
	if cfg.Logging.AnonymizeIP != true || cfg.GeoIP.AutoUpdate != true || !cfg.Server.Enabled {
		t.Fatalf("defaults for bool fields broken: %+v", cfg)
	}
}

const minimalYAML = `
version: 1
server:
  enabled: true
  listen: "127.0.0.1:18080"
  log_level: info
hook:
  timeout_ms: 30
  max_timeout_ms: 50
  fallback: official
health:
  interval_seconds: 5
  timeout_ms: 2000
  failure_threshold: 3
  recovery_threshold: 2
geoip:
  database: "./data/GeoLite2-Country.mmdb"
  auto_update: false
  cache_ttl_seconds: 60
scheduler:
  strategy: geo_weighted
  default_node: a
  weights:
    geography: 70
    health: 20
    node_weight: 10
nodes:
  - id: a
    name: A
    address: a.example.com:21117
    country: SG
regional_cost:
  TH:
    a: 25
logging:
  retention_days: 7
  max_total_size_mb: 100
  anonymize_ip: true
`

func TestDefaultsAppliedWhenFieldsOmitted(t *testing.T) {
	cfg, err := Parse([]byte(minimalYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Health.DegradedAfterFailures != 1 || cfg.Health.DegradedLatencyMs != 500 || cfg.Health.MaxConcurrency != 16 {
		t.Fatalf("health defaults missing: %+v", cfg.Health)
	}
	if cfg.GeoIP.CacheSize != 4096 || cfg.GeoIP.UpdateIntervalHours != 24 || cfg.GeoIP.UpdateTimeoutSeconds != 120 {
		t.Fatalf("geoip defaults missing: %+v", cfg.GeoIP)
	}
	if cfg.Logging.MaxFileSizeMB != 10 || cfg.Logging.MemoryEntries != 500 || cfg.Logging.File == "" {
		t.Fatalf("logging defaults missing: %+v", cfg.Logging)
	}
	if cfg.Scheduler.SameCountryCost != 5 || cfg.Scheduler.DefaultRegionCost != 50 || cfg.Scheduler.UnknownCountryCost != 50 || cfg.Scheduler.SameRegionCost != 25 {
		t.Fatalf("scheduler cost defaults missing: %+v", cfg.Scheduler)
	}
	if cfg.Admin.SessionTTLMinutes != 720 {
		t.Fatalf("admin default missing: %+v", cfg.Admin)
	}
	if cfg.Nodes[0].Weight != 100 || cfg.Nodes[0].Priority != 10 || !cfg.Nodes[0].Enabled {
		t.Fatalf("node defaults missing: %+v", cfg.Nodes[0])
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s string) string
		want   string
	}{
		{"unknown_top_level", func(s string) string { return s + "\nunknown_key: 1\n" }, "unknown"},
		{"unknown_server_field", func(s string) string {
			return strings.Replace(s, "  log_level: info", "  log_level: info\n  bogus: 1", 1)
		}, "unknown field"},
		{"bad_listen_public", func(s string) string { return strings.Replace(s, "127.0.0.1:18080", "8.8.8.8:18080", 1) }, "public"},
		{"bad_listen_host", func(s string) string { return strings.Replace(s, "127.0.0.1:18080", "example.com:18080", 1) }, "IP literal"},
		{"bad_log_level", func(s string) string { return strings.Replace(s, "log_level: info", "log_level: verbose", 1) }, "log level"},
		{"timeout_gt_max", func(s string) string { return strings.Replace(s, "timeout_ms: 30", "timeout_ms: 60", 1) }, "must not exceed"},
		{"bad_fallback", func(s string) string { return strings.Replace(s, "fallback: official", "fallback: random", 1) }, "fallback"},
		{"health_interval_negative", func(s string) string { return strings.Replace(s, "interval_seconds: 5", "interval_seconds: -5", 1) }, "interval_seconds"},
		{"health_timeout_ge_interval", func(s string) string { return strings.Replace(s, "timeout_ms: 2000", "timeout_ms: 6000", 1) }, "smaller than"},
		{"degraded_gt_failure", func(s string) string {
			return strings.Replace(s, "recovery_threshold: 2", "recovery_threshold: 2\n  degraded_after_failures: 9", 1)
		}, "degraded_after_failures"},
		{"bad_deny_cidr", func(s string) string {
			return strings.Replace(s, "recovery_threshold: 2", "recovery_threshold: 2\n  deny_cidrs: [\"not-a-cidr\"]", 1)
		}, "deny_cidrs"},
		{"default_node_missing", func(s string) string { return strings.Replace(s, "default_node: a", "default_node: nope", 1) }, "default_node"},
		{"weights_negative", func(s string) string {
			return strings.Replace(s, "    geography: 70\n    health: 20\n    node_weight: 10", "    geography: -1\n    health: 0\n    node_weight: 0", 1)
		}, "weights"},
		{"duplicate_node", func(s string) string {
			return strings.Replace(s, "  - id: a\n    name: A\n    address: a.example.com:21117\n    country: SG", "  - id: a\n    name: A\n    address: a.example.com:21117\n    country: SG\n  - id: a\n    name: B\n    address: b.example.com:21117", 1)
		}, "duplicate"},
		{"bad_node_country", func(s string) string { return strings.Replace(s, "country: SG", "country: SGP", 1) }, "country"},
		{"bad_node_weight", func(s string) string {
			return strings.Replace(s, "    country: SG", "    country: SG\n    weight: 150", 1)
		}, "weight"},
		{"matrix_unknown_node", func(s string) string { return strings.Replace(s, "  TH:\n    a: 25", "  TH:\n    ghost: 25", 1) }, "unknown node"},
		{"matrix_bad_country", func(s string) string { return strings.Replace(s, "  TH:\n    a: 25", "  THA:\n    a: 25", 1) }, "invalid country"},
		{"matrix_value_range", func(s string) string { return strings.Replace(s, "    a: 25", "    a: 101", 1) }, "out of range"},
		{"bad_override_country", func(s string) string {
			return strings.Replace(s, "  cache_ttl_seconds: 60", "  cache_ttl_seconds: 60\n  overrides:\n    - cidr: \"10.0.0.0/8\"\n      country: \"1X\"", 1)
		}, "invalid country"},
		{"bad_update_url", func(s string) string {
			return strings.Replace(s, "  cache_ttl_seconds: 60", "  cache_ttl_seconds: 60\n  update_url: \"ftp://x\"", 1)
		}, "update_url"},
		{"bad_password_hash", func(s string) string { return s + "\nadmin:\n  password_hash: \"plaintext\"\n" }, "bcrypt"},
		{"bad_rule_node", func(s string) string {
			return strings.Replace(s, "  default_node: a", "  default_node: a\n  rules:\n    - name: r1\n      node_id: ghost\n      mode: force", 1)
		}, "rule"},
		{"bad_rule_mode", func(s string) string {
			return strings.Replace(s, "  default_node: a", "  default_node: a\n  rules:\n    - name: r1\n      node_id: a\n      mode: sometimes", 1)
		}, "mode"},
		{"bad_strategy", func(s string) string { return strings.Replace(s, "strategy: geo_weighted", "strategy: ml", 1) }, "strategy"},
		{"bad_logging_file_size", func(s string) string {
			return strings.Replace(s, "  max_total_size_mb: 100", "  max_total_size_mb: 100\n  max_file_size_mb: 500", 1)
		}, "max_file_size_mb"},
	}
	base := minimalYAML
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatalf("baseline must parse: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.mutate(base)))
			if err == nil {
				t.Fatalf("expected validation error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestUnsupportedFutureVersion(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(minimalYAML, "version: 1", "version: 9", 1)))
	if err == nil || !strings.Contains(err.Error(), "unsupported config version") {
		t.Fatalf("expected unsupported version error, got %v", err)
	}
}

func TestMigrateV0AddsVersion(t *testing.T) {
	v0 := strings.Replace(minimalYAML, "version: 1\n", "", 1)
	migrated, err := Migrate([]byte(v0))
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !strings.Contains(string(migrated), "version: 1") {
		t.Fatalf("migrated config missing version: %s", migrated)
	}
	cfg, err := Parse([]byte(v0))
	if err != nil || cfg.Version != 1 {
		t.Fatalf("parse migrated: %v", err)
	}
}

func TestCloneAndSanitized(t *testing.T) {
	data, _ := os.ReadFile(examplePath(t))
	cfg, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Admin.PasswordHash = "$2a$11$abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXY0123"
	clone := cfg.Clone()
	clone.Nodes[0].Weight = 1
	clone.RegionalCost["TH"]["sg-01"] = 99
	if cfg.Nodes[0].Weight != 100 || cfg.RegionalCost["TH"]["sg-01"] != 25 {
		t.Fatalf("clone is not deep")
	}
	san := cfg.Sanitized()
	if san.Admin.PasswordHash != "" {
		t.Fatalf("sanitized config leaked password hash")
	}
	if cfg.Admin.PasswordHash == "" {
		t.Fatalf("sanitized mutated original")
	}
}

func TestStoreUpdateConflictAndRollback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	rev0 := store.Revision()
	var events int
	store.OnChange(func(old, next *Config) { events++ })

	rev1, err := store.Update(rev0, func(c *Config) error {
		c.Nodes[0].Weight = 42
		return nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if rev1 == rev0 || store.Current().Nodes[0].Weight != 42 || events != 1 {
		t.Fatalf("update not applied: rev=%s weight=%d events=%d", rev1, store.Current().Nodes[0].Weight, events)
	}
	// Stale revision must be rejected.
	if _, err := store.Update(rev0, func(c *Config) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for stale revision, got %v", err)
	}
	// Invalid mutation must not touch the file or current config.
	if _, err := store.Update(rev1, func(c *Config) error { c.Nodes[0].Weight = 999; return nil }); err == nil {
		t.Fatal("expected validation error")
	}
	if store.Current().Nodes[0].Weight != 42 || store.Revision() != rev1 {
		t.Fatalf("invalid update corrupted state")
	}
	// External edit (manual) must be detected as conflict on next Update.
	manual := strings.Replace(minimalYAML, "geography: 70", "geography: 65", 1)
	if err := os.WriteFile(path, []byte(manual), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(rev1, func(c *Config) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict after external edit, got %v", err)
	}
	// Watch loop must pick up the external edit and fire OnChange.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		store.poll()
		if store.Revision() != rev1 && store.Current().Scheduler.Weights.Geography == 65 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if store.Current().Scheduler.Weights.Geography != 65 || events != 2 {
		t.Fatalf("watch did not apply external edit: geo=%d events=%d", store.Current().Scheduler.Weights.Geography, events)
	}
	// Corrupted external edit must keep the previous valid config.
	if err := os.WriteFile(path, []byte("version: 1\nserver: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.poll()
	if store.Current().Scheduler.Weights.Geography != 65 || store.LastReloadError() == "" {
		t.Fatalf("corrupt edit should keep previous config and record error: %q", store.LastReloadError())
	}
	// An API update can repair the corrupted file because the active revision is still the
	// last valid one (invalid external edits never advance the revision).
	revAfterCorrupt := store.Revision()
	revRepaired, err := store.Update(revAfterCorrupt, func(c *Config) error {
		c.Scheduler.Weights.Geography = 75
		return nil
	})
	if err != nil || store.Current().Scheduler.Weights.Geography != 75 || revRepaired == revAfterCorrupt {
		t.Fatalf("update should repair corrupt file: err=%v geo=%d", err, store.Current().Scheduler.Weights.Geography)
	}
	if _, err := Parse(mustRead(t, path)); err != nil {
		t.Fatalf("repaired file not valid: %v", err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStoreConcurrentUpdatesSerialized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(minimalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	applied := 0
	var mu sync.Mutex
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			// Updates without an expected revision are serialized by the store's write lock.
			if _, err := store.Update("", func(c *Config) error {
				return nil
			}); err == nil {
				mu.Lock()
				applied++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if applied != 20 {
		t.Fatalf("expected 20 serialized updates, applied=%d", applied)
	}
	// File must still be valid YAML after concurrent atomic writes.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("config corrupted after concurrent writes: %v", err)
	}
}
