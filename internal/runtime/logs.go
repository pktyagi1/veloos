// Container logs are written by containerd, not by velod. Periodic
// copy-and-truncate rotation keeps the shim's open file descriptor valid and
// needs no extra logger process. It is intentionally not a strict disk quota:
// output can grow between passes and while velod is stopped, and writes racing
// with the copy/truncate boundary can be lost.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultLogMaxBytes is a rotation target, not a per-write quota.
	DefaultLogMaxBytes int64 = 10 << 20
	// DefaultLogFiles counts the active file as well as archived snapshots.
	DefaultLogFiles = 3
	// MaxLogFiles bounds retention configuration and archive cleanup.
	MaxLogFiles      = 10
	logCheckInterval = 3 * time.Second
)

// LogChunk is a bounded response for a log follower. Generation must be sent
// back with the next offset so rotation is detected even if the file has
// already grown beyond that offset again.
type LogChunk struct {
	Data       string `json:"data"`
	NextOffset int64  `json:"next_offset"`
	Truncated  bool   `json:"truncated"`
	Generation string `json:"generation"`
}

// superviseLogs runs independently of lifecycle reconciliation: a slow image
// pull holding the mutation lock must not postpone log maintenance.
func (c *Containerd) superviseLogs(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(logCheckInterval)
	defer ticker.Stop()
	lastError := ""
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.rotateLogs(ctx)
		if ctx.Err() != nil {
			return
		}
		if message := errorText(err); message != lastError {
			if err != nil {
				logger.Warn("container log rotation failed", "error", err)
			} else {
				logger.Info("container log rotation is healthy again")
			}
			lastError = message
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rotateLogs scans only container-named active files in the private log folder.
// It also handles stopped containers and does not depend on containerd being up.
func (c *Containerd) rotateLogs(ctx context.Context) error {
	entries, err := os.ReadDir(c.logDirectory)
	if err != nil {
		return fmt.Errorf("list container logs: %w", err)
	}
	var problems []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(problems, err)...)
		}
		id, ok := strings.CutSuffix(entry.Name(), ".log")
		if !ok || !idPattern.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		c.logLock.Lock()
		err := c.rotateLog(c.logPath(id))
		c.logLock.Unlock()
		if err != nil {
			problems = append(problems, fmt.Errorf("rotate %s: %w", id, err))
		}
	}
	return errors.Join(problems...)
}

// rotateLog retains at most logFiles-1 bounded snapshots. Only the newest
// logMaxBytes of an oversized file are copied, so downtime cannot cause an
// arbitrarily large archive or a correspondingly large memory allocation.
// The caller holds logLock, shared with API reads, start and delete.
func (c *Containerd) rotateLog(path string) error {
	for index := c.logFiles; index < MaxLogFiles; index++ {
		if err := removeLogFile(path + "." + strconv.Itoa(index)); err != nil {
			return err
		}
	}
	active, err := os.OpenFile(path, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		return nil // deleted between the directory scan and taking logLock
	}
	if err != nil {
		return err
	}
	defer active.Close()
	info, err := active.Stat()
	if err != nil || info.Size() < c.logMaxBytes {
		return err
	}
	snapshot, err := os.CreateTemp(filepath.Dir(path), ".log-rotate-")
	if err != nil {
		return err
	}
	defer os.Remove(snapshot.Name())
	// SectionReader takes a fixed snapshot of the size; a busy writer cannot
	// keep this copy running indefinitely. Copy uses a small fixed buffer.
	_, copyErr := io.Copy(snapshot, io.NewSectionReader(active, info.Size()-c.logMaxBytes, c.logMaxBytes))
	if copyErr == nil {
		copyErr = snapshot.Sync()
	}
	if err := errors.Join(copyErr, snapshot.Close()); err != nil {
		return err
	}
	for index := c.logFiles - 2; index >= 1; index-- {
		if err := os.Rename(path+"."+strconv.Itoa(index), path+"."+strconv.Itoa(index+1)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(snapshot.Name(), path+".1"); err != nil {
		return err
	}
	// O_APPEND on the shim's descriptor makes its next write start at the new
	// end, rather than leaving a sparse hole at the old write position.
	return active.Truncate(0)
}

// removeLogFile treats an absent file as already removed, but reports all
// other failures (including permission and filesystem errors).
func removeLogFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// removeLogs deletes the active file and every supported archive, including
// archives left by a previous, larger retention setting.
func (c *Containerd) removeLogs(id string) error {
	c.logLock.Lock()
	defer c.logLock.Unlock()
	path := c.logPath(id)
	if err := removeLogFile(path); err != nil {
		return err
	}
	for index := 1; index < MaxLogFiles; index++ {
		if err := removeLogFile(path + "." + strconv.Itoa(index)); err != nil {
			return err
		}
	}
	return nil
}

// logGeneration identifies the active inode and the newest snapshot. A
// snapshot changes on each rotation, while the active inode remains open in
// the shim. File identities survive a velod restart without a metadata DB.
func logGeneration(path string, active os.FileInfo) (string, error) {
	inode := active.Sys().(*syscall.Stat_t).Ino
	archive, err := os.Stat(path + ".1")
	if os.IsNotExist(err) {
		return fmt.Sprintf("%d", inode), nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d-%d", inode, archive.Sys().(*syscall.Stat_t).Ino, archive.ModTime().UnixNano()), nil
}

// recentLogData reads the most recent maxLogBytes across the active file and
// archives. activeSize is captured by the caller so subsequent writes are
// delivered by the next follow request, not duplicated in this one.
func (c *Containerd) recentLogData(path string, active *os.File, activeSize int64) (string, error) {
	data := make([]byte, 0, maxLogBytes)
	for index := 0; index < c.logFiles && len(data) < maxLogBytes; index++ {
		file, size := active, activeSize
		if index > 0 {
			var err error
			file, err = os.Open(path + "." + strconv.Itoa(index))
			if os.IsNotExist(err) {
				break
			}
			if err != nil {
				return "", err
			}
			info, err := file.Stat()
			if err != nil {
				file.Close()
				return "", err
			}
			size = info.Size()
		}
		length := min(size, int64(maxLogBytes-len(data)))
		part, err := io.ReadAll(io.NewSectionReader(file, size-length, length))
		if index > 0 {
			file.Close()
		}
		if err != nil {
			return "", err
		}
		data = append(part, data...)
	}
	return string(data), nil
}
