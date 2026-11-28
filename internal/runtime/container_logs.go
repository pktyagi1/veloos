// This file exposes bounded container logs and incremental log cursors.
package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/containerd/errdefs"
)

// logPath returns the log file location for a container. The name has already
// been validated by idPattern, so it cannot contain "/" or "..".
func (c *Containerd) logPath(id string) string {
	return filepath.Join(c.logDirectory, id+".log")
}

// Logs returns the most recent output of a container (at most maxLogBytes).
// It only reads a file, so it does not take the mutation lock.
func (c *Containerd) Logs(ctx context.Context, id string) (string, error) {
	chunk, err := c.LogsFrom(ctx, id, -1, "")
	return chunk.Data, err
}

// LogsFrom reads one bounded log chunk beginning at offset. An offset of -1
// requests the recent tail, matching Logs; nonnegative offsets are byte offsets
// used by the CLI to follow the active file. A changed generation resets the
// reader to the retained tail and explicitly reports possible lost output.
func (c *Containerd) LogsFrom(ctx context.Context, id string, offset int64, generation string) (LogChunk, error) {
	if offset < -1 {
		return LogChunk{}, fmt.Errorf("%w: log offset must be -1 or greater", errdefs.ErrInvalidArgument)
	}
	if _, _, err := c.managedContainer(ctx, id); err != nil {
		return LogChunk{}, err
	}
	c.logLock.RLock()
	defer c.logLock.RUnlock()
	file, err := os.Open(c.logPath(id))
	if os.IsNotExist(err) {
		return LogChunk{}, fmt.Errorf("%w: no logs yet; start this container first", errdefs.ErrNotFound)
	}
	if err != nil {
		return LogChunk{}, fmt.Errorf("open container log: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return LogChunk{}, fmt.Errorf("inspect container log: %w", err)
	}
	currentGeneration, err := logGeneration(c.logPath(id), info)
	if err != nil {
		return LogChunk{}, fmt.Errorf("inspect log rotation: %w", err)
	}
	start := offset
	truncated := start >= 0 && (start > info.Size() || generation != "" && generation != currentGeneration)
	if start == -1 || truncated {
		data, err := c.recentLogData(c.logPath(id), file, info.Size())
		if err != nil {
			return LogChunk{}, fmt.Errorf("read recent logs: %w", err)
		}
		return LogChunk{Data: data, NextOffset: info.Size(), Truncated: truncated, Generation: currentGeneration}, nil
	}
	buffer := make([]byte, maxLogBytes)
	count, err := file.ReadAt(buffer, start)
	if err != nil && err != io.EOF {
		return LogChunk{}, fmt.Errorf("read container log: %w", err)
	}
	return LogChunk{Data: string(buffer[:count]), NextOffset: start + int64(count), Generation: currentGeneration}, nil
}
