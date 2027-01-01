package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
)

func testLogger() *logging.Logger {
	return logging.New(logging.Options{Level: "debug", MemoryEntries: 50, DisablePeriodicPrune: true})
}

// buildTestDB creates a synthetic GeoLite2-Country-shaped MMDB from CIDR -> country map.
func buildTestDB(t *testing.T, networks map[string]string) []byte {
	t.Helper()
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType: "GeoLite2-Country", RecordSize: 24, IPVersion: 6,
		IncludeReservedNetworks: true, DisableMetadataPointers: true,
		BuildEpoch: 1700000000,
	})
	if err != nil {
		t.Fatalf("mmdbwriter.New: %v", err)
	}
	for cidr, country := range networks {
		prefix := netip.MustParsePrefix(cidr)
		ipnet := &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}
		rec := mmdbtype.Map{
			"country":            mmdbtype.Map{"iso_code": mmdbtype.String(country)},
			"registered_country": mmdbtype.Map{"iso_code": mmdbtype.String(country)},
		}
		if err := tree.Insert(ipnet, rec); err != nil {
			t.Fatalf("insert %s: %v", cidr, err)
		}
	}
	var buf bytes.Buffer
	if _, err := tree.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return buf.Bytes()
}

var testGeoNetworks = map[string]string{
	"192.0.2.0/24":    "SG",
	"198.51.100.0/24": "MY",
	"203.0.113.0/24":  "TH",
	"2001:db8:1::/48": "VN",
	"2001:db8:2::/48": "JP",
}

func newTestService(t *testing.T, dbPath string, updateURL string, overrides ...config.GeoOverride) *Service {
	t.Helper()
	cfg := config.GeoIPConfig{
		Database: dbPath, AutoUpdate: false, CacheTTLSeconds: 60, CacheSize: 64,
		UpdateURL: updateURL, UpdateIntervalHours: 24, UpdateTimeoutSeconds: 10, Overrides: overrides,
	}
	svc := New(func() config.GeoIPConfig { return cfg }, testLogger())
	return svc
}

func TestLookupCountriesAndNormalization(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.mmdb")
	if err := os.WriteFile(dbPath, buildTestDB(t, testGeoNetworks), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, dbPath, "")
	if err := svc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if st := svc.Status(); !st.Available || st.DatabaseType != "GeoLite2-Country" || st.IPVersion != 6 || st.NodeCount == 0 {
		t.Fatalf("unexpected status: %+v", st)
	}
	cases := []struct {
		ip, country, source string
	}{
		{"192.0.2.5", "SG", "mmdb"},
		{"198.51.100.7", "MY", "mmdb"},
		{"203.0.113.9", "TH", "mmdb"},
		{"2001:db8:1::5", "VN", "mmdb"},
		{"192.0.2.6", "SG", "mmdb"},
		{"::ffff:192.0.2.5", "SG", "cache"}, // IPv4-mapped IPv6 normalized to IPv4 -> same cache key
		{"8.8.8.8", "", "not_found"},
		{"10.1.2.3", "", "non_public"},
		{"127.0.0.1", "", "non_public"},
		{"fc00::1", "", "non_public"},
		{"169.254.169.254", "", "non_public"},
		{"2001:db8:9::1", "", "not_found"},
	}
	for _, tc := range cases {
		country, source := svc.Lookup(netip.MustParseAddr(tc.ip))
		if country != tc.country || source != tc.source {
			t.Errorf("Lookup(%s) = (%q,%q), want (%q,%q)", tc.ip, country, source, tc.country, tc.source)
		}
	}
	if _, source := svc.Lookup(netip.Addr{}); source != "invalid" {
		t.Errorf("zero addr source=%q want invalid", source)
	}
	// Cache hit rate must be positive after repeated lookups.
	if cs := svc.Status().Cache; cs.Hits == 0 || cs.Size == 0 || cs.Capacity != 64 {
		t.Errorf("unexpected cache stats: %+v", cs)
	}
}

func TestOverridesLongestPrefix(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.mmdb")
	if err := os.WriteFile(dbPath, buildTestDB(t, testGeoNetworks), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, dbPath, "",
		config.GeoOverride{CIDR: "192.0.2.0/24", Country: "JP"},
		config.GeoOverride{CIDR: "192.0.2.128/25", Country: "KR"},
		config.GeoOverride{CIDR: "10.0.0.0/8", Country: "CN"},
	)
	if err := svc.Reload(); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ ip, country, source string }{
		{"192.0.2.5", "JP", "override"},   // /24 override applies; the /25 does not contain .5
		{"192.0.2.200", "KR", "override"}, // longest prefix wins
		{"198.51.100.7", "MY", "mmdb"},    // untouched DB record
		{"10.9.8.7", "CN", "override"},    // private range override allowed
	}
	for _, tc := range cases {
		got, source := svc.Lookup(netip.MustParseAddr(tc.ip))
		if got != tc.country || source != tc.source {
			t.Errorf("Lookup(%s)=(%q,%q), want (%q,%q)", tc.ip, got, source, tc.country, tc.source)
		}
	}
	// Sync with changed overrides rebuilds the override table and purges the cache.
	svc.cfgFn = func() config.GeoIPConfig {
		return config.GeoIPConfig{Database: dbPath, CacheTTLSeconds: 60, CacheSize: 64,
			Overrides: []config.GeoOverride{{CIDR: "198.51.100.0/24", Country: "ID"}}}
	}
	svc.Sync()
	if got, _ := svc.Lookup(netip.MustParseAddr("198.51.100.7")); got != "ID" {
		t.Errorf("override update not applied, got %q", got)
	}
	if got, _ := svc.Lookup(netip.MustParseAddr("10.9.8.7")); got != "" {
		t.Errorf("removed override still active, got %q", got)
	}
}

func TestCacheLRUAndTTL(t *testing.T) {
	c := NewCache(2, 40*time.Millisecond)
	a, b, d := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.3")
	c.Put(a, "SG")
	c.Put(b, "MY")
	if _, ok := c.Get(a); !ok { // a becomes most recent
		t.Fatal("expected hit for a")
	}
	c.Put(d, "TH") // evicts b (least recently used)
	if _, ok := c.Get(b); ok {
		t.Fatal("expected b evicted")
	}
	if v, ok := c.Get(d); !ok || v != "TH" {
		t.Fatalf("expected d cached, got %q %v", v, ok)
	}
	st := c.Stats()
	if st.Evictions != 1 || st.Hits != 2 || st.Misses != 1 || st.Size != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := c.Get(d); ok {
		t.Fatal("expected TTL expiry")
	}
	if st := c.Stats(); st.Expirations < 1 {
		t.Fatalf("expected expiration counter, got %+v", st)
	}
}

func TestMissingAndCorruptDatabase(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.mmdb")
	svc := newTestService(t, missing, "")
	if err := svc.Reload(); err == nil {
		t.Fatal("expected reload error for missing db")
	}
	if c, src := svc.Lookup(netip.MustParseAddr("192.0.2.1")); c != "" || src != "no_database" {
		t.Fatalf("lookup without db = (%q,%q)", c, src)
	}
	if svc.Status().Available {
		t.Fatal("status must report unavailable")
	}

	// Valid DB then corrupt file on disk: Reload fails but keeps previous reader.
	dbPath := filepath.Join(dir, "db.mmdb")
	if err := os.WriteFile(dbPath, buildTestDB(t, testGeoNetworks), 0o600); err != nil {
		t.Fatal(err)
	}
	svc2 := newTestService(t, dbPath, "")
	if err := svc2.Reload(); err != nil {
		t.Fatal(err)
	}
	// Replace the file atomically (rename) with corrupted content, as an operator or the updater
	// would: the old inode stays valid for the already-mapped reader.
	badPath := filepath.Join(dir, "bad.mmdb")
	if err := os.WriteFile(badPath, []byte("corrupted-data-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(badPath, dbPath); err != nil {
		t.Fatal(err)
	}
	if err := svc2.Reload(); err == nil {
		t.Fatal("expected error for corrupt db")
	}
	if c, src := svc2.Lookup(netip.MustParseAddr("192.0.2.5")); c != "SG" {
		t.Fatalf("previous valid database was not kept, got %q (source %s)", c, src)
	}
	if st := svc2.Status(); !st.Available || st.LastError == "" {
		t.Fatalf("expected available=true with last_error, got %+v", st)
	}
}

func TestUpdateValidatesBeforeReplacing(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.mmdb")
	original := buildTestDB(t, testGeoNetworks)
	if err := os.WriteFile(dbPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	var mode atomic.Int32 // 0=ok v2, 1=garbage, 2=404, 3=gzip v3
	gzipV3 := func() []byte {
		raw := buildTestDB(t, map[string]string{"192.0.2.0/24": "KR"})
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return buf.Bytes()
	}()
	var lastQuery string
	var wantLicense string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.RawQuery
		switch mode.Load() {
		case 0:
			_, _ = w.Write(buildTestDB(t, map[string]string{"192.0.2.0/24": "JP"}))
		case 1:
			_, _ = w.Write([]byte("not-an-mmdb-file-not-an-mmdb-file-not-an-mmdb-file-not-an-mmdb-file"))
		case 2:
			http.NotFound(w, r)
		case 3:
			_, _ = w.Write(gzipV3)
		}
	}))
	defer srv.Close()

	svc := newTestService(t, dbPath, srv.URL+"/db.mmdb?license_key=${RRM_GEOIP_LICENSE_KEY}")
	if err := svc.Reload(); err != nil {
		t.Fatal(err)
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "SG" {
		t.Fatalf("initial lookup = %q", c)
	}
	// Missing license key env must fail without contacting the server.
	t.Setenv("RRM_GEOIP_LICENSE_KEY", "")
	if err := svc.Update(context.Background()); err == nil {
		t.Fatal("expected license key error")
	}
	if st := svc.Status(); st.LastUpdateError == "" {
		t.Fatal("expected last_update_error recorded")
	}
	// With the key set, the placeholder is substituted and the query is sent.
	wantLicense = "license_key=test-key-123"
	t.Setenv("RRM_GEOIP_LICENSE_KEY", "test-key-123")
	mode.Store(0)
	if err := svc.Update(context.Background()); err != nil {
		t.Fatalf("update v2: %v", err)
	}
	if lastQuery != wantLicense {
		t.Fatalf("license query = %q, want %q", lastQuery, wantLicense)
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "JP" {
		t.Fatalf("after update lookup = %q, want JP", c)
	}
	if _, err := os.Stat(dbPath + ".bak"); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}
	bak, _ := os.ReadFile(dbPath + ".bak")
	if !bytes.Equal(bak, original) {
		t.Fatal("backup does not equal the previous database")
	}
	// Invalid payload must be rejected and the previous DB kept.
	mode.Store(1)
	if err := svc.Update(context.Background()); err == nil {
		t.Fatal("expected validation failure for garbage payload")
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "JP" {
		t.Fatalf("invalid update replaced database: %q", c)
	}
	if st := svc.Status(); !st.Available || st.LastUpdateError == "" {
		t.Fatalf("status after failed update: %+v", st)
	}
	// HTTP error keeps the previous DB too.
	mode.Store(2)
	if err := svc.Update(context.Background()); err == nil {
		t.Fatal("expected HTTP error")
	}
	mode.Store(3)
	if err := svc.Update(context.Background()); err != nil {
		t.Fatalf("gzip update: %v", err)
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "KR" {
		t.Fatalf("after gzip update lookup = %q, want KR", c)
	}
	// Same payload again is a no-op success.
	if err := svc.Update(context.Background()); err != nil {
		t.Fatalf("idempotent update: %v", err)
	}
	// Never leak the license key in the status error message.
	st := svc.Status()
	if st.LastUpdateError != "" && bytes.Contains([]byte(st.LastUpdateError), []byte("test-key-123")) {
		t.Fatal("license key leaked in status error")
	}
	b, _ := json.Marshal(st)
	if bytes.Contains(b, []byte("test-key-123")) {
		t.Fatal("license key leaked in status JSON")
	}
}

func TestValidateDatabaseFileRejectsNonMMDB(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.mmdb")
	_ = os.WriteFile(p, []byte("hello world, definitely not mmdb, padding padding padding padding padding padding padding padding"), 0o600)
	if err := ValidateDatabaseFile(p); err == nil {
		t.Fatal("expected validation error")
	}
	good := filepath.Join(dir, "good.mmdb")
	_ = os.WriteFile(good, buildTestDB(t, testGeoNetworks), 0o600)
	if err := ValidateDatabaseFile(good); err != nil {
		t.Fatalf("valid db rejected: %v", err)
	}
}

func TestContinentTable(t *testing.T) {
	cases := map[string]string{"SG": "AS", "TH": "AS", "VN": "AS", "OM": "AS", "MY": "AS", "US": "NA", "DE": "EU", "GB": "EU", "BR": "SA", "AU": "OC", "ZA": "AF", "zz": "", "": ""}
	for c, want := range cases {
		if got := Continent(c); got != want {
			t.Errorf("Continent(%q)=%q want %q", c, got, want)
		}
	}
}

// TestLookupDuringHotSwap is the regression test for the use-after-close race: Reload
// (which closes the previous mmap-backed reader) must be safe against concurrent Lookups.
// Run with -race.
func TestLookupDuringHotSwap(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "hot.mmdb")
	if err := os.WriteFile(dbPath, buildTestDB(t, testGeoNetworks), 0o600); err != nil {
		t.Fatal(err)
	}
	// The current database path is guarded like the real cfgFn (which reads an immutable
	// config snapshot): the hot-swap goroutine and the main goroutine both touch it.
	var dbMu sync.Mutex
	curDB := dbPath
	cfgFn := func() config.GeoIPConfig {
		dbMu.Lock()
		p := curDB
		dbMu.Unlock()
		return config.GeoIPConfig{
			Database: p, AutoUpdate: false, CacheTTLSeconds: 1, CacheSize: 16,
			UpdateIntervalHours: 24, UpdateTimeoutSeconds: 10,
		}
	}
	svc := New(cfgFn, testLogger())
	if err := svc.Reload(); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	// Lookup hammer.
	go func() {
		defer wg.Done()
		ips := []netip.Addr{
			netip.MustParseAddr("192.0.2.7"),
			netip.MustParseAddr("198.51.100.9"),
			netip.MustParseAddr("203.0.113.5"),
			netip.MustParseAddr("2001:db8:1::5"),
			netip.MustParseAddr("9.9.9.9"),
		}
		for {
			select {
			case <-stop:
				return
			default:
				for _, ip := range ips {
					_, _ = svc.Lookup(ip)
				}
			}
		}
	}()
	// Hot swaps: re-open the same database repeatedly, which closes the previous reader.
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			select {
			case <-stop:
				return
			default:
				_ = svc.Reload()
			}
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		// Swap to a different file and back so Sync takes both branches too.
		dbMu.Lock()
		curDB = filepath.Join(dir, "missing.mmdb")
		dbMu.Unlock()
		svc.Sync()
		dbMu.Lock()
		curDB = dbPath
		dbMu.Unlock()
		svc.Sync()
	}
	close(stop)
	wg.Wait()
	if c, src := svc.Lookup(netip.MustParseAddr("192.0.2.7")); c != "SG" || src != "mmdb" && src != "cache" {
		t.Fatalf("service unusable after hot swaps: %q %q", c, src)
	}
}

func TestUpdateMonthlyPlaceholderFallsBackOn404(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.mmdb")
	if err := os.WriteFile(dbPath, buildTestDB(t, testGeoNetworks), 0o600); err != nil {
		t.Fatal(err)
	}
	gzKR := func() []byte {
		raw := buildTestDB(t, map[string]string{"192.0.2.0/24": "KR"})
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return buf.Bytes()
	}()
	now := time.Now().UTC()
	cur, prev := monthKey(now, 0), monthKey(now, -1)
	var all404 atomic.Bool
	var hits []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		if !all404.Load() && strings.HasSuffix(r.URL.Path, prev+".mmdb.gz") {
			_, _ = w.Write(gzKR)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	svc := newTestService(t, dbPath, srv.URL+"/dbip-country-lite-${YYYY-MM}.mmdb.gz")
	if err := svc.Reload(); err != nil {
		t.Fatal(err)
	}
	// Current month not published yet (404) -> previous month must be used.
	if err := svc.Update(context.Background()); err != nil {
		t.Fatalf("update with month fallback: %v", err)
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "KR" {
		t.Fatalf("lookup after fallback = %q, want KR", c)
	}
	mu.Lock()
	order := append([]string(nil), hits...)
	mu.Unlock()
	if len(order) != 2 || !strings.HasSuffix(order[0], cur+".mmdb.gz") || !strings.HasSuffix(order[1], prev+".mmdb.gz") {
		t.Fatalf("request order = %v, want current month then previous month", order)
	}
	// Every month 404 -> error recorded and the previous database kept.
	all404.Store(true)
	if err := svc.Update(context.Background()); err == nil {
		t.Fatal("expected failure when all candidate months 404")
	}
	if c, _ := svc.Lookup(netip.MustParseAddr("192.0.2.5")); c != "KR" {
		t.Fatalf("failed update replaced database: %q", c)
	}
	if st := svc.Status(); st.LastUpdateError == "" {
		t.Fatal("expected last_update_error recorded")
	}
}
