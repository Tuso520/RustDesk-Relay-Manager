package logging

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLevelParsing(t *testing.T) {
	cases := map[string]Level{"debug": LevelDebug, "INFO": LevelInfo, "warn": LevelWarn, "warning": LevelWarn, "error": LevelError, "": LevelInfo}
	for in, want := range cases {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLevel(%q)=(%v,%v) want %v", in, got, err, want)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Error("expected error for invalid level")
	}
}

func TestAnonymizeIP(t *testing.T) {
	cases := map[string]string{
		"203.0.113.45":        "203.0.113.x",
		"::ffff:203.0.113.45": "203.0.113.x",
		"2001:db8:1:2::5":     "2001:db8:1::x",
		"not-an-ip":           "not-an-ip",
		"":                    "",
	}
	for in, want := range cases {
		if got := AnonymizeIPString(in); got != want {
			t.Errorf("AnonymizeIPString(%q)=%q want %q", in, got, want)
		}
	}
}

func TestLoggerStructuredOutputAndFiltering(t *testing.T) {
	var out bytes.Buffer
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log")
	l := New(Options{Level: "info", File: logPath, MemoryEntries: 10, AnonymizeIP: true, Stdout: &out, DisablePeriodicPrune: true})
	defer l.Close()
	l.Debug("comp", "hidden debug")
	l.Info("comp", "visible info", "ip", l.AnonymizeIP("203.0.113.9"), "n", 3)
	l.Warn("other", "visible warn")
	l.Error("comp", "visible error")

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), out.String())
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatalf("stdout line not JSON: %v", err)
	}
	if e.Level != "info" || e.Component != "comp" || e.Message != "visible info" || e.Fields["ip"] != "203.0.113.x" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	fileData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(string(fileData)), "\n")+1 != 3 {
		t.Fatalf("file should have 3 lines: %q", fileData)
	}
	// Ring query: newest first, filters.
	all := l.QueryLogs(10, LevelDebug, "", time.Time{})
	if len(all) != 3 || all[0].Message != "visible error" || all[2].Message != "visible info" {
		t.Fatalf("ring order wrong: %+v", all)
	}
	if w := l.QueryLogs(10, LevelWarn, "", time.Time{}); len(w) != 2 {
		t.Fatalf("level filter: %+v", w)
	}
	if c := l.QueryLogs(10, LevelDebug, "other", time.Time{}); len(c) != 1 || c[0].Message != "visible warn" {
		t.Fatalf("component filter: %+v", c)
	}
	if s := l.QueryLogs(10, LevelDebug, "", time.Now().Add(time.Minute)); len(s) != 0 {
		t.Fatalf("since filter: %+v", s)
	}
	if lim := l.QueryLogs(2, LevelDebug, "", time.Time{}); len(lim) != 2 {
		t.Fatalf("limit: %d", len(lim))
	}
	// Ring capacity bound: cap 10, we only wrote 3; push 20 more to wrap.
	for i := 0; i < 20; i++ {
		l.Info("wrap", "msg")
	}
	if got := l.QueryLogs(100, LevelDebug, "wrap", time.Time{}); len(got) != 10 {
		t.Fatalf("ring capacity not enforced: %d", len(got))
	}
	// Reconfigure: enable debug & switch level.
	l.Reconfigure(Options{Level: "debug", File: "", MemoryEntries: 10, AnonymizeIP: false})
	l.Debug("comp", "now visible")
	if got := l.QueryLogs(1, LevelDebug, "", time.Time{}); len(got) != 1 || got[0].Message != "now visible" {
		t.Fatalf("reconfigure level failed: %+v", got)
	}
	if l.AnonymizeIP("203.0.113.9") != "203.0.113.9" {
		t.Fatal("anonymize should be disabled after reconfigure")
	}
}

func TestThrottledLogging(t *testing.T) {
	var out bytes.Buffer
	l := New(Options{Level: "debug", MemoryEntries: 50, Stdout: &out, DisablePeriodicPrune: true})
	defer l.Close()
	for i := 0; i < 5; i++ {
		l.LogThrottled("k", 60*time.Millisecond, LevelWarn, "comp", "repeated failure", map[string]any{"code": 7})
	}
	entries := l.QueryLogs(10, LevelDebug, "", time.Time{})
	if len(entries) != 1 {
		t.Fatalf("expected 1 throttled entry, got %d", len(entries))
	}
	time.Sleep(80 * time.Millisecond)
	l.LogThrottled("k", 60*time.Millisecond, LevelWarn, "comp", "repeated failure", map[string]any{"code": 7})
	entries = l.QueryLogs(10, LevelDebug, "", time.Time{})
	if len(entries) != 2 {
		t.Fatalf("expected 2nd entry after interval, got %d", len(entries))
	}
	if sup, ok := entries[0].Fields["suppressed"].(int); !ok || sup != 4 {
		t.Fatalf("expected suppressed=4 in folded entry, got %+v", entries[0].Fields)
	}
	// Different keys are throttled independently.
	l.LogThrottled("k2", time.Hour, LevelWarn, "comp", "other failure", nil)
	if got := l.QueryLogs(10, LevelDebug, "", time.Time{}); len(got) != 3 {
		t.Fatalf("independent key throttled wrongly: %d", len(got))
	}
}

func TestRotatingWriterRotationAndRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relay-manager.log")
	w, err := newRotatingWriter(path, 200, 470, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := strings.Repeat("x", 49) + "\n"
	for i := 0; i < 30; i++ {
		_, _ = w.Write([]byte(line))
	}
	entries, _ := os.ReadDir(dir)
	var total int64
	var rotated int
	for _, e := range entries {
		info, _ := e.Info()
		total += info.Size()
		if e.Name() != "relay-manager.log" {
			rotated++
		}
	}
	if rotated == 0 {
		t.Fatal("expected rotated files")
	}
	if total > 470+200 {
		t.Fatalf("total size %d exceeds budget (maxTotal 470 + active file)", total)
	}
	// Active file must stay under the per-file limit.
	if st, _ := os.Stat(path); st.Size() > 200 {
		t.Fatalf("active file size %d exceeds max file bytes", st.Size())
	}
	// Expired rotated files are removed on prune.
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "relay-manager.log" {
			old := time.Now().Add(-48 * time.Hour)
			_ = os.Chtimes(filepath.Join(dir, e.Name()), old, old)
		}
	}
	w.Prune()
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "relay-manager.log" {
			t.Fatalf("expired rotated file not pruned: %s", e.Name())
		}
	}
}

func TestLoggerNeverBlocksOnBadFile(t *testing.T) {
	// Point the log file at an existing directory: opening fails, logger stays usable on stdout.
	dir := t.TempDir()
	var out bytes.Buffer
	l := New(Options{Level: "info", File: dir, MemoryEntries: 5, Stdout: &out, DisablePeriodicPrune: true})
	defer l.Close()
	l.Error("comp", "still works")
	if !strings.Contains(out.String(), "still works") {
		t.Fatal("logger stopped emitting after file error")
	}
}
