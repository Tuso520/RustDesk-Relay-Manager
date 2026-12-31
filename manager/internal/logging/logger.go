// Package logging provides structured JSON logging with level filtering, file rotation,
// IP anonymization, throttling of repeated messages and a bounded in-memory ring buffer
// used by the management API. Log write failures never propagate to callers.
package logging

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Level is a syslog-style severity.
type Level int32

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	}
	return "info"
}

// ParseLevel parses debug/info/warn/error (case-insensitive).
func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug, nil
	case "info", "":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	}
	return LevelInfo, fmt.Errorf("invalid log level %q (want debug|info|warn|error)", s)
}

// Entry is one structured log record.
type Entry struct {
	Time      time.Time      `json:"time"`
	Level     string         `json:"level"`
	Component string         `json:"component,omitempty"`
	Message   string         `json:"message"`
	Fields    map[string]any `json:"fields,omitempty"`
}

// Options configures the logger.
type Options struct {
	Level                string
	File                 string
	MaxFileSizeMB        int
	MaxTotalSizeMB       int
	RetentionDays        int
	MemoryEntries        int
	AnonymizeIP          bool
	Stdout               io.Writer
	DisablePeriodicPrune bool
}

type throttleState struct {
	last       time.Time
	suppressed int
}

const maxThrottleKeys = 512

// Logger is a concurrency-safe structured logger.
type Logger struct {
	mu        sync.Mutex
	opts      Options
	level     atomic.Int32
	anonymize atomic.Bool
	file      *RotatingWriter
	stdout    io.Writer
	ring      *ringBuffer
	throttle  map[string]*throttleState
	dropped   atomic.Uint64
	stopCh    chan struct{}
	closeOnce sync.Once
}

// New creates a logger. File problems are reported to stderr but do not fail startup.
func New(opts Options) *Logger {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	lv, err := ParseLevel(opts.Level)
	if err != nil {
		lv = LevelInfo
	}
	if opts.MemoryEntries <= 0 {
		opts.MemoryEntries = 500
	}
	if opts.MaxFileSizeMB <= 0 {
		opts.MaxFileSizeMB = 10
	}
	if opts.MaxTotalSizeMB <= 0 {
		opts.MaxTotalSizeMB = 100
	}
	if opts.RetentionDays <= 0 {
		opts.RetentionDays = 7
	}
	l := &Logger{
		opts:     opts,
		stdout:   opts.Stdout,
		throttle: make(map[string]*throttleState),
		stopCh:   make(chan struct{}),
	}
	l.level.Store(int32(lv))
	l.anonymize.Store(opts.AnonymizeIP)
	if opts.File != "" {
		w, ferr := newRotatingWriter(opts.File, int64(opts.MaxFileSizeMB)<<20, int64(opts.MaxTotalSizeMB)<<20, time.Duration(opts.RetentionDays)*24*time.Hour)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "relay-manager: log file disabled (%v)\n", ferr)
		} else {
			l.file = w
		}
	}
	if !opts.DisablePeriodicPrune {
		go l.pruneLoop()
	}
	return l
}

func (l *Logger) pruneLoop() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-t.C:
			l.mu.Lock()
			if l.file != nil {
				l.file.Prune()
			}
			l.mu.Unlock()
		}
	}
}

// Close flushes and closes log files and stops background pruning.
func (l *Logger) Close() {
	l.closeOnce.Do(func() {
		close(l.stopCh)
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.file != nil {
			_ = l.file.Close()
		}
	})
}

// Reconfigure applies hot-reloaded logging options.
func (l *Logger) Reconfigure(opts Options) {
	lv, err := ParseLevel(opts.Level)
	if err != nil {
		lv = LevelInfo
	}
	l.level.Store(int32(lv))
	l.anonymize.Store(opts.AnonymizeIP)
	// Only rebuild the file writer when path/limits actually changed.
	l.mu.Lock()
	defer l.mu.Unlock()
	if opts.File == "" {
		if l.file != nil {
			_ = l.file.Close()
			l.file = nil
		}
		l.opts = mergeCore(l.opts, opts)
		return
	}
	cur := l.opts
	if cur.File == opts.File && cur.MaxFileSizeMB == opts.MaxFileSizeMB && cur.MaxTotalSizeMB == opts.MaxTotalSizeMB && cur.RetentionDays == opts.RetentionDays && l.file != nil {
		l.opts = mergeCore(cur, opts)
		return
	}
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	w, ferr := newRotatingWriter(opts.File, int64(opts.MaxFileSizeMB)<<20, int64(opts.MaxTotalSizeMB)<<20, time.Duration(opts.RetentionDays)*24*time.Hour)
	if ferr != nil {
		fmt.Fprintf(os.Stderr, "relay-manager: log file disabled (%v)\n", ferr)
	} else {
		l.file = w
	}
	l.opts = mergeCore(cur, opts)
}

func mergeCore(cur, next Options) Options {
	cur.Level = next.Level
	cur.AnonymizeIP = next.AnonymizeIP
	cur.File = next.File
	cur.MaxFileSizeMB = next.MaxFileSizeMB
	cur.MaxTotalSizeMB = next.MaxTotalSizeMB
	cur.RetentionDays = next.RetentionDays
	return cur
}

// Enabled reports whether a record at the given level would be written.
func (l *Logger) Enabled(level Level) bool {
	return int32(level) >= l.level.Load()
}

// AnonymizeIP returns a privacy-preserving representation of ip when anonymization is on.
func (l *Logger) AnonymizeIP(ip string) string {
	if ip == "" {
		return ""
	}
	if !l.anonymize.Load() {
		return ip
	}
	return AnonymizeIPString(ip)
}

// AnonymizeIPString masks the host part of an IP address:
// IPv4 203.0.113.45 -> 203.0.113.x, IPv6 2001:db8:1:2::5 -> 2001:db8:1::x.
// Invalid input is returned as-is.
func AnonymizeIPString(s string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return s
	}
	addr = addr.Unmap()
	if addr.Is4() {
		b := addr.As4()
		return fmt.Sprintf("%d.%d.%d.x", b[0], b[1], b[2])
	}
	b := addr.As16()
	return fmt.Sprintf("%x:%x:%x::x", uint16(b[0])<<8|uint16(b[1]), uint16(b[2])<<8|uint16(b[3]), uint16(b[4])<<8|uint16(b[5]))
}

// Log writes a structured record at the given level.
func (l *Logger) Log(level Level, component, msg string, fields map[string]any) {
	if !l.Enabled(level) {
		return
	}
	entry := Entry{
		Time:      time.Now().UTC(),
		Level:     level.String(),
		Component: component,
		Message:   msg,
		Fields:    fields,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stdout != nil {
		_, _ = l.stdout.Write(data)
	}
	if l.file != nil {
		_, _ = l.file.Write(data)
	}
	if l.ring == nil {
		l.ring = newRingBuffer(l.opts.MemoryEntries)
	}
	l.ring.Push(entry)
}

func toFields(kv []any) map[string]any {
	if len(kv) == 0 {
		return nil
	}
	m := make(map[string]any, (len(kv)+1)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			key = fmt.Sprint(kv[i])
		}
		m[key] = kv[i+1]
	}
	return m
}

func (l *Logger) Debug(component, msg string, kv ...any) {
	l.Log(LevelDebug, component, msg, toFields(kv))
}

func (l *Logger) Info(component, msg string, kv ...any) {
	l.Log(LevelInfo, component, msg, toFields(kv))
}

func (l *Logger) Warn(component, msg string, kv ...any) {
	l.Log(LevelWarn, component, msg, toFields(kv))
}

func (l *Logger) Error(component, msg string, kv ...any) {
	l.Log(LevelError, component, msg, toFields(kv))
}

// LogThrottled emits at most one record per key per minInterval, folding suppressed
// occurrences into the next emitted record. High-frequency repeated errors use this.
func (l *Logger) LogThrottled(key string, minInterval time.Duration, level Level, component, msg string, fields map[string]any) {
	if !l.Enabled(level) {
		return
	}
	now := time.Now()
	l.mu.Lock()
	st, ok := l.throttle[key]
	if !ok {
		if len(l.throttle) >= maxThrottleKeys {
			// Drop entries that have been quiet for a while; bounded memory guarantee.
			for k, v := range l.throttle {
				if now.Sub(v.last) > 10*minInterval && now.Sub(v.last) > time.Minute {
					delete(l.throttle, k)
				}
			}
			if len(l.throttle) >= maxThrottleKeys {
				l.throttle = make(map[string]*throttleState)
			}
		}
		st = &throttleState{}
		l.throttle[key] = st
	}
	if !st.last.IsZero() && now.Sub(st.last) < minInterval {
		st.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := st.suppressed
	st.suppressed = 0
	st.last = now
	l.mu.Unlock()
	if suppressed > 0 {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["suppressed"] = suppressed
	}
	l.Log(level, component, msg, fields)
}

// QueryLogs returns entries newest-first from the in-memory ring buffer.
func (l *Logger) QueryLogs(limit int, minLevel Level, component string, since time.Time) []Entry {
	if limit <= 0 {
		limit = 100
	}
	l.mu.Lock()
	ring := l.ring
	l.mu.Unlock()
	if ring == nil {
		return []Entry{}
	}
	return ring.Query(limit, minLevel, component, since)
}

// LogFileStats reports file writer health (dropped writes, last error, active size).
func (l *Logger) LogFileStats() (dropped uint64, lastErr string, size int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return l.dropped.Load(), "", 0
	}
	return l.file.Stats()
}

// ringBuffer is a fixed-capacity in-memory log buffer.
type ringBuffer struct {
	mu      sync.Mutex
	entries []Entry
	next    int
	full    bool
}

func newRingBuffer(capacity int) *ringBuffer {
	if capacity <= 0 {
		capacity = 500
	}
	return &ringBuffer{entries: make([]Entry, capacity)}
}

func (r *ringBuffer) Push(e Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[r.next] = e
	r.next++
	if r.next >= len(r.entries) {
		r.next = 0
		r.full = true
	}
}

func (r *ringBuffer) Query(limit int, minLevel Level, component string, since time.Time) []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Entry, 0, limit)
	n := len(r.entries)
	idx := r.next - 1
	count := r.next
	if r.full {
		count = n
		idx = r.next - 1
		if idx < 0 {
			idx = n - 1
		}
	}
	for i := 0; i < count && len(out) < limit; i++ {
		var e Entry
		if idx < 0 {
			idx = n - 1
		}
		e = r.entries[idx]
		idx--
		if e.Time.IsZero() {
			continue
		}
		if e.Level == "" {
			continue
		}
		el, err := ParseLevel(e.Level)
		if err != nil || el < minLevel {
			continue
		}
		if component != "" && e.Component != component {
			continue
		}
		if !since.IsZero() && e.Time.Before(since) {
			continue
		}
		out = append(out, e)
	}
	return out
}
