// Written by Gemini CLI
// This file is licensed under the MIT License.
// See the LICENSE file for details.

package connectivity

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	defaultMaxLogBytes   = 10 * 1024 * 1024 // 10 MiB
	defaultMaxLogBackups = 3
)

// RotatingFileWriter appends lines to a local file and rotates it when the file
// exceeds maxBytes so background logging can never fill container disk.
type RotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
}

// NewRotatingFileWriter creates parent directories if needed and opens path for
// appending with owner-only permissions.
func NewRotatingFileWriter(path string, maxBytes int64, maxBackups int) (*RotatingFileWriter, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("invalid log path: %q", path)
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxLogBytes
	}
	if maxBackups < 0 {
		maxBackups = 0
	}

	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create log directory %s: %w", dir, err)
	}

	w := &RotatingFileWriter{
		path:       cleanPath,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.openAppendLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RotatingFileWriter) openAppendLocked() error {
	// #nosec G304 -- log path is operator-configured via CONNECTIVITY_LOG_PATH
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", w.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat log file %s: %w", w.path, err)
	}
	w.file = f
	w.size = info.Size()
	return nil
}

// WriteLine writes a single line (adding a trailing newline if absent),
// rotating the file first if the write would exceed maxBytes.
func (w *RotatingFileWriter) WriteLine(line []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		if err := w.openAppendLocked(); err != nil {
			return err
		}
	}

	buf := line
	if len(buf) == 0 || buf[len(buf)-1] != '\n' {
		buf = make([]byte, len(line)+1)
		copy(buf, line)
		buf[len(line)] = '\n'
	}

	if w.maxBytes > 0 && w.size > 0 && w.size+int64(len(buf)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return err
		}
	}

	n, err := w.file.Write(buf)
	w.size += int64(n)
	if err != nil {
		return fmt.Errorf("write log line: %w", err)
	}
	return nil
}

func (w *RotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			return fmt.Errorf("close log file before rotate: %w", err)
		}
		w.file = nil
	}

	if w.maxBackups == 0 {
		if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove rotated log file: %w", err)
		}
	} else {
		oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
		if err := os.Remove(oldest); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove oldest backup %s: %w", oldest, err)
		}
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", w.path, i)
			dst := fmt.Sprintf("%s.%d", w.path, i+1)
			if err := os.Rename(src, dst); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("rotate backup %s to %s: %w", src, dst, err)
			}
		}
		firstBackup := fmt.Sprintf("%s.1", w.path)
		if err := os.Rename(w.path, firstBackup); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("rotate current log to %s: %w", firstBackup, err)
		}
	}

	// #nosec G304 -- log path is operator-configured via CONNECTIVITY_LOG_PATH
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("reopen log file %s after rotate: %w", w.path, err)
	}
	w.file = f
	w.size = 0
	return nil
}

// Close flushes and closes the underlying log file.
func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
