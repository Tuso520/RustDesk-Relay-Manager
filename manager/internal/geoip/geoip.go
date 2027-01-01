// Package geoip resolves public client IP addresses to ISO country codes using a local
// MaxMind-compatible MMDB database, with overrides, a bounded TTL cache and a validated
// hot-swappable database updater. It never calls online lookup services per request.
package geoip

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oschwald/maxminddb-golang"

	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
)

const (
	// defaultMaxMindURL is the MaxMind GeoLite2 Country direct MMDB download endpoint.
	// ${RRM_GEOIP_LICENSE_KEY} is substituted from the environment at download time only.
	defaultMaxMindURL = "https://download.maxmind.com/app/geoip_download?edition_id=GeoLite2-Country&license_key=${RRM_GEOIP_LICENSE_KEY}&suffix=mmdb"
	licenseKeyEnv     = "RRM_GEOIP_LICENSE_KEY"
	maxDatabaseBytes  = 256 << 20
	minDatabaseBytes  = 512
)

type mmdbRecord struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	RegisteredCountry struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"registered_country"`
}

type overrideEntry struct {
	prefix  netip.Prefix
	country string
}

type readerState struct {
	reader    *maxminddb.Reader
	path      string
	fileSize  int64
	sha256    string
	modTime   time.Time
	loadedAt  time.Time
	dbType    string
	buildTime uint
	ipVersion uint
	nodeCount uint
}

// Status is a JSON-friendly snapshot of the GeoIP subsystem.
type Status struct {
	Path                string     `json:"path"`
	Available           bool       `json:"available"`
	DatabaseType        string     `json:"database_type,omitempty"`
	BuildEpoch          uint       `json:"build_epoch,omitempty"`
	IPVersion           uint       `json:"ip_version,omitempty"`
	NodeCount           uint       `json:"node_count,omitempty"`
	FileSize            int64      `json:"file_size"`
	SHA256              string     `json:"sha256,omitempty"`
	LoadedAt            *time.Time `json:"loaded_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	Overrides           int        `json:"overrides"`
	Cache               CacheStats `json:"cache"`
	AutoUpdate          bool       `json:"auto_update"`
	UpdateURLConfigured bool       `json:"update_url_configured"`
	Updating            bool       `json:"updating"`
	LastUpdateAttempt   *time.Time `json:"last_update_attempt,omitempty"`
	LastUpdateSuccess   *time.Time `json:"last_update_success,omitempty"`
	LastUpdateError     string     `json:"last_update_error,omitempty"`
}

// Service is the GeoIP lookup + database management component.
type Service struct {
	cfgFn func() config.GeoIPConfig
	log   *logging.Logger

	mu        sync.RWMutex
	state     *readerState
	loadErr   string
	overrides []overrideEntry
	cache     *Cache
	cacheCap  int
	cacheTTL  time.Duration

	updateMu      sync.Mutex
	updating      atomic.Bool
	lastAttempt   time.Time
	lastSuccess   time.Time
	lastUpdateErr string

	stopCh   chan struct{}
	stopOnce sync.Once
	nowFn    func() time.Time
}

// New creates the GeoIP service. A missing or invalid database is not fatal: lookups
// then report unknown and the scheduler falls back to its default strategy.
func New(cfgFn func() config.GeoIPConfig, log *logging.Logger) *Service {
	s := &Service{
		cfgFn:    cfgFn,
		log:      log,
		stopCh:   make(chan struct{}),
		nowFn:    time.Now,
		cacheCap: 4096, cacheTTL: time.Hour,
	}
	cfg := cfgFn()
	s.applySettingsLocked(cfg, true)
	return s
}

// applySettingsLocked requires s.mu to be held (or single-threaded init).
func (s *Service) applySettingsLocked(cfg config.GeoIPConfig, init bool) {
	ttl := time.Duration(cfg.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	capacity := cfg.CacheSize
	if capacity <= 0 {
		capacity = 4096
	}
	if s.cache == nil || capacity != s.cacheCap {
		s.cache = NewCache(capacity, ttl)
		s.cacheCap = capacity
	} else {
		s.cache.SetTTL(ttl)
	}
	s.cacheTTL = ttl
	overrides := buildOverrides(cfg.Overrides)
	changed := !overrideEqual(s.overrides, overrides)
	if changed || init {
		s.overrides = overrides
		if s.cache != nil {
			s.cache.Purge()
		}
	}
}

func buildOverrides(in []config.GeoOverride) []overrideEntry {
	out := make([]overrideEntry, 0, len(in))
	for _, o := range in {
		p, err := netip.ParsePrefix(o.CIDR)
		if err != nil {
			continue
		}
		out = append(out, overrideEntry{prefix: p.Masked(), country: strings.ToUpper(o.Country)})
	}
	// Longest prefix first so the most specific override wins.
	sort.SliceStable(out, func(i, j int) bool { return out[i].prefix.Bits() > out[j].prefix.Bits() })
	return out
}

func overrideEqual(a, b []overrideEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Start begins the background maintenance loop (database reload on change, auto update).
func (s *Service) Start(ctx context.Context) {
	go s.loop(ctx)
}

// Stop terminates the background loop.
func (s *Service) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

func (s *Service) loop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	s.Sync()
	// Initial auto-update attempt if the database is missing or stale.
	s.maybeAutoUpdate(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-t.C:
			s.Sync()
			s.maybeAutoUpdate(ctx)
		}
	}
}

// Sync reconciles the in-memory state with the configured database path and file contents.
func (s *Service) Sync() {
	cfg := s.cfgFn()
	s.mu.Lock()
	s.applySettingsLocked(cfg, false)
	state := s.state
	s.mu.Unlock()

	if state == nil || state.path != cfg.Database {
		_ = s.Reload()
		return
	}
	st, err := os.Stat(cfg.Database)
	if err != nil {
		s.mu.Lock()
		if s.state != nil {
			s.state = nil
			s.cache.Purge()
		}
		s.loadErr = err.Error()
		s.mu.Unlock()
		s.log.LogThrottled("geoip_stat", 60*time.Second, logging.LevelWarn, "geoip", "GeoIP database unavailable; using default scheduling strategy", map[string]any{"path": cfg.Database, "error": err.Error()})
		return
	}
	if st.Size() != state.fileSize || !st.ModTime().Equal(state.modTime) {
		_ = s.Reload()
	}
}

// Reload opens the configured MMDB file and atomically swaps it in. On failure the previous
// valid database (if any) remains active.
func (s *Service) Reload() error {
	cfg := s.cfgFn()
	path := cfg.Database
	st, err := os.Stat(path)
	if err != nil {
		s.mu.Lock()
		s.loadErr = err.Error()
		s.mu.Unlock()
		return fmt.Errorf("stat geoip database: %w", err)
	}
	sum, err := fileSHA256(path)
	if err != nil {
		s.mu.Lock()
		s.loadErr = err.Error()
		s.mu.Unlock()
		return err
	}
	// Skip re-opening when the exact same file is already loaded.
	s.mu.RLock()
	cur := s.state
	s.mu.RUnlock()
	if cur != nil && cur.path == path && cur.sha256 == sum && cur.fileSize == st.Size() {
		s.mu.Lock()
		s.loadErr = ""
		s.mu.Unlock()
		return nil
	}
	reader, err := maxminddb.Open(path)
	if err != nil {
		s.mu.Lock()
		s.loadErr = err.Error()
		s.mu.Unlock()
		s.log.LogThrottled("geoip_open", 60*time.Second, logging.LevelWarn, "geoip", "Failed to open GeoIP database; keeping previous state", map[string]any{"path": path, "error": err.Error()})
		return fmt.Errorf("open geoip database: %w", err)
	}
	md := reader.Metadata
	next := &readerState{
		reader: reader, path: path, fileSize: st.Size(), sha256: sum, modTime: st.ModTime(),
		loadedAt: s.nowFn().UTC(), dbType: md.DatabaseType, buildTime: md.BuildEpoch, ipVersion: uint(md.IPVersion), nodeCount: uint(md.NodeCount),
	}
	s.mu.Lock()
	old := s.state
	s.state = next
	s.loadErr = ""
	s.cache.Purge()
	s.mu.Unlock()
	if old != nil && old.reader != nil {
		_ = old.reader.Close()
	}
	if s.log != nil {
		s.log.Info("geoip", "GeoIP database loaded", "database_type", md.DatabaseType, "build_epoch", md.BuildEpoch, "nodes", md.NodeCount, "sha256", short(sum), "size_bytes", st.Size())
	}
	return nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Lookup resolves a country code for ip. The second return value describes the source of the
// answer: "override", "cache", "mmdb", "non_public", "invalid", "no_database", "not_found".
// An empty country with any source other than "override" means unknown.
func (s *Service) Lookup(ip netip.Addr) (country string, source string) {
	addr := ip.Unmap()
	if !addr.IsValid() {
		return "", "invalid"
	}
	// The reader-backed state is captured and used under RLock: Reload may concurrently
	// swap and close the previous reader (mmap-backed), so the lookup itself must hold
	// the read lock to stay safe against database hot-swaps. The mmdb lookup is a few
	// microseconds, so holding RLock here does not create meaningful contention.
	s.mu.RLock()
	for _, o := range s.overrides {
		if o.prefix.Contains(addr) {
			s.mu.RUnlock()
			return o.country, "override"
		}
	}
	if !isPublicAddr(addr) {
		s.mu.RUnlock()
		return "", "non_public"
	}
	cache := s.cache
	if c, ok := cache.Get(addr); ok {
		s.mu.RUnlock()
		if c == "" {
			return "", "cache"
		}
		return c, "cache"
	}
	state := s.state
	if state == nil || state.reader == nil {
		s.mu.RUnlock()
		cache.Put(addr, "")
		return "", "no_database"
	}
	var rec mmdbRecord
	err := state.reader.Lookup(addr.AsSlice(), &rec)
	s.mu.RUnlock()
	if err != nil {
		return "", "mmdb_error"
	}
	code := strings.ToUpper(rec.Country.ISOCode)
	if code == "" {
		code = strings.ToUpper(rec.RegisteredCountry.ISOCode)
	}
	if len(code) != 2 {
		code = ""
	}
	cache.Put(addr, code)
	if code == "" {
		return "", "not_found"
	}
	return code, "mmdb"
}

// isPublicAddr reports whether addr is a globally routable unicast address. Private,
// loopback, link-local, multicast and unspecified addresses are never geo-resolved.
func isPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	return !(addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast())
}

// Status returns a snapshot of the GeoIP subsystem state.
func (s *Service) Status() Status {
	cfg := s.cfgFn()
	s.mu.RLock()
	state := s.state
	loadErr := s.loadErr
	overrides := len(s.overrides)
	cache := s.cache
	s.mu.RUnlock()

	st := Status{
		Path: cfg.Database, Available: state != nil, Overrides: overrides,
		AutoUpdate: cfg.AutoUpdate, UpdateURLConfigured: cfg.UpdateURL != "", Updating: s.updating.Load(),
	}
	if cache != nil {
		st.Cache = cache.Stats()
	}
	if state != nil {
		loaded := state.loadedAt
		st.DatabaseType = state.dbType
		st.BuildEpoch = state.buildTime
		st.IPVersion = state.ipVersion
		st.NodeCount = state.nodeCount
		st.FileSize = state.fileSize
		st.SHA256 = state.sha256
		st.LoadedAt = &loaded
	}
	if loadErr != "" {
		st.LastError = loadErr
	}
	s.updateMu.Lock()
	if !s.lastAttempt.IsZero() {
		t := s.lastAttempt
		st.LastUpdateAttempt = &t
	}
	if !s.lastSuccess.IsZero() {
		t := s.lastSuccess
		st.LastUpdateSuccess = &t
	}
	st.LastUpdateError = s.lastUpdateErr
	s.updateMu.Unlock()
	return st
}

func (s *Service) maybeAutoUpdate(ctx context.Context) {
	cfg := s.cfgFn()
	if !cfg.AutoUpdate {
		return
	}
	interval := time.Duration(cfg.UpdateIntervalHours) * time.Hour
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	s.updateMu.Lock()
	last := s.lastSuccess
	attempt := s.lastAttempt
	s.updateMu.Unlock()
	if last.IsZero() {
		// Seed from the database file modification time so restarts don't re-download.
		if st, err := os.Stat(cfg.Database); err == nil {
			last = st.ModTime()
			s.updateMu.Lock()
			if s.lastSuccess.IsZero() {
				s.lastSuccess = last
			}
			s.updateMu.Unlock()
		}
	}
	if !last.IsZero() && s.nowFn().Sub(last) < interval {
		return
	}
	if !attempt.IsZero() && s.nowFn().Sub(attempt) < time.Hour {
		return
	}
	go func() {
		uctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.UpdateTimeoutSeconds)*time.Second)
		defer cancel()
		if err := s.Update(uctx); err != nil {
			s.log.LogThrottled("geoip_auto_update", 10*time.Minute, logging.LevelWarn, "geoip", "GeoIP database auto update failed; keeping current database", map[string]any{"error": sanitizeErr(err)})
		}
	}()
}

func sanitizeErr(err error) string {
	// Never leak license keys embedded in download URLs.
	msg := err.Error()
	if idx := strings.Index(msg, "license_key="); idx >= 0 {
		end := idx + len("license_key=")
		for end < len(msg) && msg[end] != '&' && msg[end] != ' ' && msg[end] != ')' {
			end++
		}
		msg = msg[:idx+len("license_key=")] + "***" + msg[end:]
	}
	return msg
}

// monthKey renders the UTC month of t shifted by offset months as YYYY-MM.
// It normalises to the first of the month so month arithmetic never skips a month.
func monthKey(t time.Time, offset int) string {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, offset, 0).Format("2006-01")
}

// Update downloads a new MMDB database from the configured URL, verifies it and atomically
// replaces the current database. On any failure the previous database stays in use.
func (s *Service) Update(ctx context.Context) error {
	if !s.updating.CompareAndSwap(false, true) {
		return fmt.Errorf("geoip update already in progress")
	}
	defer s.updating.Store(false)

	cfg := s.cfgFn()
	s.updateMu.Lock()
	s.lastAttempt = s.nowFn().UTC()
	s.updateMu.Unlock()
	fail := func(err error) error {
		s.updateMu.Lock()
		s.lastUpdateErr = sanitizeErr(err)
		s.updateMu.Unlock()
		return err
	}

	rawURL := cfg.UpdateURL
	if rawURL == "" {
		if os.Getenv(licenseKeyEnv) == "" {
			return fail(fmt.Errorf("geoip update_url is not configured and %s is not set", licenseKeyEnv))
		}
		rawURL = defaultMaxMindURL
	}
	if strings.Contains(rawURL, "${"+licenseKeyEnv+"}") {
		key := os.Getenv(licenseKeyEnv)
		if key == "" {
			return fail(fmt.Errorf("%s is not set but required by geoip.update_url", licenseKeyEnv))
		}
		rawURL = strings.ReplaceAll(rawURL, "${"+licenseKeyEnv+"}", key)
	}
	// Monthly free databases (DB-IP Lite etc.) are published with a delay at the
	// start of a month. Support ${YYYY-MM} (current UTC month) and, when it was
	// used, fall back to up to three previous months on HTTP 404.
	monthly := strings.Contains(rawURL, "${YYYY-MM}")
	if monthly {
		rawURL = strings.ReplaceAll(rawURL, "${YYYY-MM}", monthKey(s.nowFn().UTC(), 0))
	}
	timeout := time.Duration(cfg.UpdateTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	candidates := []string{rawURL}
	if monthly {
		for i := 1; i <= 3; i++ {
			candidates = append(candidates, strings.ReplaceAll(cfg.UpdateURL, "${YYYY-MM}", monthKey(s.nowFn().UTC(), -i)))
		}
	}
	var resp *http.Response
	for i, u := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return fail(fmt.Errorf("build geoip download request: %v", sanitizeErr(err)))
		}
		req.Header.Set("User-Agent", "rustdesk-relay-manager/1.0")
		resp, err = client.Do(req)
		if err != nil {
			return fail(fmt.Errorf("download geoip database: %v", sanitizeErr(err)))
		}
		if resp.StatusCode == http.StatusNotFound && monthly && i < len(candidates)-1 {
			_ = resp.Body.Close()
			continue
		}
		break
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("download geoip database: unexpected HTTP status %d", resp.StatusCode))
	}

	target := cfg.Database
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fail(fmt.Errorf("prepare geoip directory: %w", err))
	}
	tmp, err := os.CreateTemp(dir, ".geoip-*.tmp")
	if err != nil {
		return fail(fmt.Errorf("create temp file: %w", err))
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()

	var src io.Reader = io.LimitReader(resp.Body, maxDatabaseBytes+1)
	// Transparently decompress gzip payloads (e.g. DB-IP Lite *.mmdb.gz).
	br := newPeekReader(src)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gerr := gzip.NewReader(br)
		if gerr != nil {
			_ = tmp.Close()
			return fail(fmt.Errorf("invalid gzip payload: %w", gerr))
		}
		src = gz
	} else {
		src = br
	}
	written, err := copyLimited(tmp, src, maxDatabaseBytes)
	if err != nil {
		_ = tmp.Close()
		return fail(fmt.Errorf("download geoip database: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if written < minDatabaseBytes {
		return fail(fmt.Errorf("downloaded file is too small (%d bytes); rejected", written))
	}
	if err := ValidateDatabaseFile(tmpName); err != nil {
		return fail(fmt.Errorf("downloaded database failed validation: %w", err))
	}
	newSum, err := fileSHA256(tmpName)
	if err != nil {
		return fail(err)
	}

	s.mu.RLock()
	cur := s.state
	s.mu.RUnlock()
	if cur != nil && cur.sha256 == newSum {
		// Already running this exact database version.
		s.updateMu.Lock()
		s.lastSuccess = s.nowFn().UTC()
		s.lastUpdateErr = ""
		s.updateMu.Unlock()
		return nil
	}
	if _, err := os.Stat(target); err == nil {
		if err := copyFile(target, target+".bak"); err != nil {
			return fail(fmt.Errorf("backup current database: %w", err))
		}
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fail(fmt.Errorf("replace database: %w", err))
	}
	tmpName = ""
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	if err := s.Reload(); err != nil {
		// Restore the previous database if the freshly downloaded one cannot be loaded.
		if _, serr := os.Stat(target + ".bak"); serr == nil {
			_ = copyFile(target+".bak", target)
			_ = s.Reload()
		}
		return fail(fmt.Errorf("load downloaded database: %w", err))
	}
	s.updateMu.Lock()
	s.lastSuccess = s.nowFn().UTC()
	s.lastUpdateErr = ""
	s.updateMu.Unlock()
	if s.log != nil {
		s.log.Info("geoip", "GeoIP database updated", "sha256", short(newSum), "size_bytes", written)
	}
	return nil
}

// ValidateDatabaseFile performs structural verification of an MMDB file before use.
func ValidateDatabaseFile(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() < minDatabaseBytes {
		return fmt.Errorf("file too small (%d bytes)", st.Size())
	}
	reader, err := maxminddb.Open(path)
	if err != nil {
		return fmt.Errorf("not a valid MMDB database: %w", err)
	}
	defer reader.Close()
	md := reader.Metadata
	if md.DatabaseType == "" {
		return fmt.Errorf("missing database_type metadata")
	}
	if md.NodeCount == 0 {
		return fmt.Errorf("empty search tree")
	}
	if md.IPVersion != 4 && md.IPVersion != 6 {
		return fmt.Errorf("unsupported IP version %d", md.IPVersion)
	}
	var rec mmdbRecord
	// A lookup must not return a decoding error; ICANN special-use IPs always exist in
	// country databases, so any error here indicates a malformed database.
	if err := reader.Lookup(net.ParseIP("8.8.8.8"), &rec); err != nil {
		return fmt.Errorf("lookup test failed: %w", err)
	}
	return nil
}

func copyLimited(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("payload exceeds %d bytes limit", limit)
	}
	return n, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// peekReader is a tiny buffered reader supporting Peek without consuming data.
type peekReader struct {
	r   io.Reader
	buf []byte
}

func newPeekReader(r io.Reader) *peekReader {
	return &peekReader{r: r}
}

func (p *peekReader) Peek(n int) ([]byte, error) {
	for len(p.buf) < n {
		tmp := make([]byte, n-len(p.buf))
		m, err := p.r.Read(tmp)
		p.buf = append(p.buf, tmp[:m]...)
		if err != nil {
			return p.buf, err
		}
	}
	return p.buf[:n], nil
}

func (p *peekReader) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	return p.r.Read(b)
}
