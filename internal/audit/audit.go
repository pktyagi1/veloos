// Package audit keeps a permanent record of "who did what, and did it work".
//
// This is different from normal diagnostic logs (which help developers debug).
// An audit trail answers questions like "who deleted container web-1 at 10:42?".
// Each action is written as one JSON object per line ("JSON Lines" format), for
// example:
//
//	{"timestamp":"2025-01-01T10:42:00Z","actor":"admin","action":"container.delete","target":"web-1","outcome":"success"}
//
// Passwords, tokens and container log content are never written here.
package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultMaxBytes is the per-file rotation threshold; one record may exceed it.
	DefaultMaxBytes int64 = 10 << 20
	// DefaultFileCount includes the active audit file and its retained archives.
	DefaultFileCount = 5

	minFileCount = 2
	maxFileCount = 10
)

// Record is one line of the audit file.
type Record struct {
	Timestamp time.Time `json:"timestamp"`        // always UTC, so records from different hosts compare correctly
	Actor     string    `json:"actor"`            // username, or "unauthenticated" for failed logins
	Action    string    `json:"action"`           // e.g. "auth.login", "container.start"
	Target    string    `json:"target,omitempty"` // e.g. a container name; omitted when empty
	Outcome   string    `json:"outcome"`          // "intent", "success" or "failure"
}

// Recorder writes audit Records to any io.Writer.
//
// io.Writer is a tiny Go interface ("anything with a Write method"). In
// production we pass an open file; in tests we pass an in-memory buffer. This
// is a simple example of reusable design: the Recorder does not care where the
// data goes.
type Recorder struct {
	mu        sync.Mutex // ensures two records are never interleaved on the same line
	writer    io.Writer
	file      *os.File
	path      string
	size      int64
	maxBytes  int64
	fileCount int
	closed    bool
}

// New creates a Recorder that writes to the given destination.
func New(writer io.Writer) *Recorder { return &Recorder{writer: writer} }

// OpenFile opens a private JSON-lines audit file with bounded rotation.
// fileCount includes the active file; older records use suffixes .1, .2, etc.
func OpenFile(path string, maxBytes int64, fileCount int) (*Recorder, error) {
	if maxBytes <= 0 {
		return nil, errors.New("audit file size limit must be positive")
	}
	if fileCount < minFileCount || fileCount > maxFileCount {
		return nil, fmt.Errorf("audit file count must be between %d and %d", minFileCount, maxFileCount)
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect audit file: %w", err)
	}
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
		return nil, errors.New("audit file must be a regular owner-only file; symbolic links are not allowed")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open audit file: %w", err)
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("inspect opened audit file: %w", err), file.Close())
	}
	current, pathErr := os.Lstat(path)
	if pathErr != nil || !current.Mode().IsRegular() || current.Mode().Perm()&0o077 != 0 ||
		!opened.Mode().IsRegular() || opened.Mode().Perm()&0o077 != 0 || !os.SameFile(current, opened) {
		return nil, errors.Join(errors.New("audit file changed while opening or is not private"), file.Close())
	}
	return &Recorder{
		writer: file, file: file, path: path, size: opened.Size(),
		maxBytes: maxBytes, fileCount: fileCount,
	}, nil
}

// Write appends one audit record and makes sure it is safely on disk before
// returning. Callers treat an error as serious: an action that cannot be audited
// should not silently succeed.
func (r *Recorder) Write(actor, action, target, outcome string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := Record{Timestamp: time.Now().UTC(), Actor: actor, Action: action, Target: target, Outcome: outcome}
	if r.closed {
		return errors.New("write audit record: recorder is closed")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode audit record: %w", err)
	}
	data = append(data, '\n')
	if r.file != nil {
		if r.size > 0 && r.size+int64(len(data)) > r.maxBytes {
			if err := r.rotate(); err != nil {
				return fmt.Errorf("rotate audit file: %w", err)
			}
		}
		written, err := r.file.Write(data)
		r.size += int64(written)
		if err != nil {
			return fmt.Errorf("write audit record: %w", err)
		}
		if written != len(data) {
			return fmt.Errorf("write audit record: %w", io.ErrShortWrite)
		}
		if err := r.file.Sync(); err != nil {
			return fmt.Errorf("sync audit record: %w", err)
		}
		return nil
	}
	written, err := r.writer.Write(data)
	if err != nil {
		return fmt.Errorf("write audit record: %w", err)
	}
	if written != len(data) {
		return fmt.Errorf("write audit record: %w", io.ErrShortWrite)
	}
	// The operating system may keep written data in memory for a while. Sync
	// forces it onto the disk, so a power cut cannot lose the record.
	// We only call Sync if the writer has that method (real files do; test
	// buffers do not). The ".(interface{ Sync() error })" is a type assertion:
	// it asks "does this value also have a Sync method?".
	if syncer, ok := r.writer.(interface{ Sync() error }); ok {
		if err := syncer.Sync(); err != nil {
			return fmt.Errorf("sync audit record: %w", err)
		}
	}
	return nil
}

// rotate shifts retained archives, then makes the current file the newest
// archive. If a filesystem operation fails, it reopens the active file so
// subsequent requests can report the same audit failure rather than panic.
func (r *Recorder) rotate() error {
	if err := r.file.Sync(); err != nil {
		return err
	}
	if err := r.file.Close(); err != nil {
		r.closed = true
		return err
	}
	r.file = nil
	restoreActive := func(operationErr error) error {
		file, openErr := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND, 0)
		if openErr != nil {
			r.closed = true
			return errors.Join(operationErr, fmt.Errorf("reopen audit file: %w", openErr))
		}
		info, statErr := file.Stat()
		if statErr != nil {
			r.closed = true
			return errors.Join(operationErr, fmt.Errorf("inspect reopened audit file: %w", statErr), file.Close())
		}
		r.file, r.size = file, info.Size()
		r.writer = file
		return operationErr
	}

	oldest := fmt.Sprintf("%s.%d", r.path, r.fileCount-1)
	exists, err := validateAuditFile(oldest)
	if err != nil {
		return restoreActive(err)
	}
	if exists {
		if err := os.Remove(oldest); err != nil {
			return restoreActive(fmt.Errorf("remove oldest audit archive: %w", err))
		}
	}
	for index := r.fileCount - 2; index >= 1; index-- {
		source := fmt.Sprintf("%s.%d", r.path, index)
		exists, err := validateAuditFile(source)
		if err != nil {
			return restoreActive(err)
		}
		if !exists {
			continue
		}
		if err := os.Rename(source, fmt.Sprintf("%s.%d", r.path, index+1)); err != nil {
			return restoreActive(fmt.Errorf("shift audit archive %s: %w", source, err))
		}
	}
	if err := os.Rename(r.path, r.path+".1"); err != nil {
		return restoreActive(fmt.Errorf("archive active audit file: %w", err))
	}
	file, err := os.OpenFile(r.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		rollbackErr := os.Rename(r.path+".1", r.path)
		return restoreActive(errors.Join(fmt.Errorf("create active audit file: %w", err), rollbackErr))
	}
	r.file, r.writer, r.size = file, file, 0
	directory, err := os.Open(filepath.Dir(r.path))
	if err != nil {
		return fmt.Errorf("open audit directory for sync: %w", err)
	}
	if err := errors.Join(directory.Sync(), directory.Close()); err != nil {
		return fmt.Errorf("sync audit directory: %w", err)
	}
	return nil
}

func validateAuditFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect audit archive %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return false, fmt.Errorf("audit archive %s must be a regular owner-only file", path)
	}
	return true, nil
}

// Close syncs and closes the file-backed recorder.
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.file == nil {
		return nil
	}
	return errors.Join(r.file.Sync(), r.file.Close())
}
