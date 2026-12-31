package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// RotatingWriter is a size-bounded log file writer with age/size based retention.
// Write never returns an error to the caller: log write failures must never affect scheduling.
type RotatingWriter struct {
	mu            sync.Mutex
	dir           string
	baseName      string // e.g. relay-manager.log
	stem          string // e.g. relay-manager
	maxFileBytes  int64
	maxTotalBytes int64
	retention     time.Duration
	file          *os.File
	size          int64
	dropped       uint64
	lastErr       string
}

func newRotatingWriter(path string, maxFileBytes, maxTotalBytes int64, retention time.Duration) (*RotatingWriter, error) {
	if path == "" {
		return nil, fmt.Errorf("empty log file path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	w := &RotatingWriter{
		dir:           filepath.Dir(abs),
		baseName:      filepath.Base(abs),
		stem:          strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)),
		maxFileBytes:  maxFileBytes,
		maxTotalBytes: maxTotalBytes,
		retention:     retention,
	}
	if err := os.MkdirAll(w.dir, 0o750); err != nil {
		return nil, err
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	w.pruneLocked()
	return w, nil
}

func (w *RotatingWriter) openLocked() error {
	f, err := os.OpenFile(filepath.Join(w.dir, w.baseName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.file = f
	w.size = st.Size()
	return nil
}

// Write appends p to the active log file, rotating first when the size limit would be exceeded.
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			w.dropLocked(err)
			return len(p), nil
		}
	}
	if w.maxFileBytes > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxFileBytes {
		if err := w.rotateLocked(); err != nil {
			w.dropLocked(err)
			return len(p), nil
		}
	}
	n, err := w.file.Write(p)
	if err != nil {
		w.dropLocked(err)
		return len(p), nil
	}
	w.size += int64(n)
	return len(p), nil
}

func (w *RotatingWriter) dropLocked(err error) {
	w.dropped++
	w.lastErr = err.Error()
}

func (w *RotatingWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Sync()
		_ = w.file.Close()
		w.file = nil
	}
	active := filepath.Join(w.dir, w.baseName)
	rotated := filepath.Join(w.dir, fmt.Sprintf("%s-%s.log", w.stem, time.Now().UTC().Format("20060102-150405.000")))
	if err := os.Rename(active, rotated); err != nil && !os.IsNotExist(err) {
		// Reopen the active file so logging can continue even if renaming failed.
		_ = w.openLocked()
		return err
	}
	if err := w.openLocked(); err != nil {
		return err
	}
	w.pruneLocked()
	return nil
}

// pruneLocked deletes rotated log files beyond the retention window or total size budget.
func (w *RotatingWriter) pruneLocked() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	type logFile struct {
		path string
		mod  time.Time
		size int64
	}
	var rotated []logFile
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name != w.baseName && !(strings.HasPrefix(name, w.stem+"-") && strings.HasSuffix(name, ".log")) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		if name != w.baseName {
			rotated = append(rotated, logFile{path: filepath.Join(w.dir, name), mod: info.ModTime(), size: info.Size()})
		}
	}
	// Oldest first.
	sort.Slice(rotated, func(i, j int) bool {
		if rotated[i].mod.Equal(rotated[j].mod) {
			return rotated[i].path < rotated[j].path
		}
		return rotated[i].mod.Before(rotated[j].mod)
	})
	cutoff := time.Now().Add(-w.retention)
	remaining := make([]logFile, 0, len(rotated))
	for _, f := range rotated {
		if w.retention > 0 && f.mod.Before(cutoff) {
			if err := os.Remove(f.path); err == nil {
				total -= f.size
				continue
			}
		}
		remaining = append(remaining, f)
	}
	if w.maxTotalBytes > 0 {
		for _, f := range remaining {
			if total <= w.maxTotalBytes {
				break
			}
			if err := os.Remove(f.path); err == nil {
				total -= f.size
			}
		}
	}
}

// Close closes the active log file.
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	_ = w.file.Sync()
	err := w.file.Close()
	w.file = nil
	return err
}

// Stats reports write failures and the current active file size.
func (w *RotatingWriter) Stats() (dropped uint64, lastErr string, size int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dropped, w.lastErr, w.size
}

// Prune forces a retention pass (used on startup and periodically).
func (w *RotatingWriter) Prune() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pruneLocked()
}
