package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Store owns the active configuration snapshot and its backing YAML file.
// Readers use Current() (lock-free). Writers go through Update(), which performs
// optimistic concurrency checks, validation, atomic file replacement and hot swap.
type Store struct {
	path string

	writeMu sync.Mutex // serializes file writes and reloads

	current  atomic.Pointer[Config]
	revision atomic.Value // string
	loadedAt atomic.Value // time.Time
	lastErr  atomic.Value // string

	cbMu      sync.Mutex
	callbacks []func(old, new *Config)
}

// NewStore creates a store bound to a config file path. Call Load before use.
func NewStore(path string) *Store {
	s := &Store{path: path}
	s.revision.Store("")
	s.loadedAt.Store(time.Time{})
	s.lastErr.Store("")
	return s
}

// Path returns the config file path.
func (s *Store) Path() string { return s.path }

// Current returns the active (immutable) configuration snapshot.
func (s *Store) Current() *Config {
	c := s.current.Load()
	if c == nil {
		return Default()
	}
	return c
}

// Revision returns the content hash of the last successfully loaded config file.
func (s *Store) Revision() string {
	v, _ := s.revision.Load().(string)
	return v
}

// LoadedAt returns when the current config was loaded.
func (s *Store) LoadedAt() time.Time {
	v, _ := s.loadedAt.Load().(time.Time)
	return v
}

// LastReloadError returns the most recent reload failure (empty if the last attempt succeeded).
func (s *Store) LastReloadError() string {
	v, _ := s.lastErr.Load().(string)
	return v
}

// OnChange registers a callback invoked after every successful config swap.
func (s *Store) OnChange(fn func(old, new *Config)) {
	s.cbMu.Lock()
	s.callbacks = append(s.callbacks, fn)
	s.cbMu.Unlock()
}

func (s *Store) notify(old, next *Config) {
	s.cbMu.Lock()
	cbs := append([]func(*Config, *Config){}, s.callbacks...)
	s.cbMu.Unlock()
	for _, fn := range cbs {
		fn(old, next)
	}
}

// Load reads and validates the initial configuration file.
func (s *Store) Load() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.loadLocked(true)
}

func (s *Store) loadLocked(notify bool) error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		s.lastErr.Store(err.Error())
		return fmt.Errorf("read config %s: %w", s.path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		s.lastErr.Store(err.Error())
		return fmt.Errorf("validate config %s: %w", s.path, err)
	}
	old := s.current.Load()
	s.current.Store(cfg)
	s.revision.Store(Hash(data))
	s.loadedAt.Store(time.Now().UTC())
	s.lastErr.Store("")
	if notify && old != nil {
		s.notify(old, cfg)
	}
	return nil
}

// Reload forces a re-read of the config file. On error the previous config stays active.
func (s *Store) Reload() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.loadLocked(true)
}

// Watch polls the config file for external edits until ctx is cancelled.
func (s *Store) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.poll()
		}
	}
}

func (s *Store) poll() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if s.LastReloadError() != err.Error() {
			s.lastErr.Store(err.Error())
		}
		return
	}
	if Hash(data) == s.Revision() {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Re-check under the write lock: Update may have just replaced the file.
	data, err = os.ReadFile(s.path)
	if err != nil {
		s.lastErr.Store(err.Error())
		return
	}
	if Hash(data) == s.Revision() {
		return
	}
	_ = s.loadLocked(true)
}

// Update applies fn to a copy of the current config, validates the result, atomically
// writes it to disk and hot-swaps it. If expectedRevision is non-empty it must match the
// current revision and the on-disk file, otherwise ErrConflict is returned.
func (s *Store) Update(expectedRevision string, fn func(cfg *Config) error) (string, error) {
	// Pick up a pending valid external edit first so manual changes are never overwritten
	// silently: the revision then changes and the caller's expectedRevision no longer matches.
	// An invalid external edit keeps the previous revision, allowing the API to repair the file.
	s.poll()
	s.writeMu.Lock()
	cur := s.current.Load()
	if cur == nil {
		s.writeMu.Unlock()
		return "", fmt.Errorf("config store not loaded")
	}
	rev := s.Revision()
	if expectedRevision != "" && expectedRevision != rev {
		s.writeMu.Unlock()
		return "", fmt.Errorf("%w (expected %s, current %s)", ErrConflict, shortRev(expectedRevision), shortRev(rev))
	}
	next := cur.Clone()
	if err := fn(next); err != nil {
		s.writeMu.Unlock()
		return "", err
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		s.writeMu.Unlock()
		return "", fmt.Errorf("invalid configuration: %w", err)
	}
	data, err := Marshal(next)
	if err != nil {
		s.writeMu.Unlock()
		return "", fmt.Errorf("encode configuration: %w", err)
	}
	// Verify the encoded YAML parses back to a valid configuration before touching the file.
	if _, err := Parse(data); err != nil {
		s.writeMu.Unlock()
		return "", fmt.Errorf("encoded configuration failed validation: %w", err)
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(s.path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := WriteFileAtomic(s.path, data, mode); err != nil {
		s.writeMu.Unlock()
		return "", fmt.Errorf("write config: %w", err)
	}
	old := cur
	s.current.Store(next)
	s.revision.Store(Hash(data))
	s.loadedAt.Store(time.Now().UTC())
	s.lastErr.Store("")
	s.writeMu.Unlock()
	s.notify(old, next)
	return Hash(data), nil
}

// EnsureFile creates the config file from seed bytes when it does not exist yet.
// Returns true when a new file was created.
func (s *Store) EnsureFile(seed []byte) (bool, error) {
	if _, err := os.Stat(s.path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return false, err
	}
	if err := WriteFileAtomic(s.path, seed, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func shortRev(r string) string {
	if len(r) > 12 {
		return r[:12]
	}
	return r
}
