// These tests use real files and an O_APPEND writer like containerd's shim.
// No root privileges or containerd daemon are needed.
package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLogRotation checks the actual retained bytes, permissions, disk target,
// and continued writes through a descriptor opened before rotation.
func TestLogRotation(t *testing.T) {
	c := &Containerd{logDirectory: t.TempDir(), logMaxBytes: 8, logFiles: 3}
	path := c.logPath("demo")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	write := func(text string) {
		t.Helper()
		if _, err := writer.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path, want string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q, want %q, error=%v", path, data, want, err)
		}
	}
	rotate := func() {
		t.Helper()
		if err := c.rotateLogs(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	write("short")
	rotate()
	read(path, "short")
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("short file rotated: %v", err)
	}
	// Overshoot (including a file grown while velod was down) must not make
	// a huge archive. Keep the newest bytes, not the beginning of the file.
	write("discarded-12345678")
	rotate()
	read(path, "")
	read(path+".1", "12345678")
	if info, err := os.Stat(path + ".1"); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("archive permissions: %v %v", info, err)
	}
	write("abcdefgh")
	rotate()
	write("ABCDEFGH")
	rotate()
	read(path+".1", "ABCDEFGH")
	read(path+".2", "abcdefgh")
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("excess archive retained: %v", err)
	}
	write("new")
	read(path, "new") // no hole at the shim's old file offset
	active, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := c.recentLogData(path, active, 3)
	active.Close()
	if err != nil || tail != "abcdefghABCDEFGHnew" {
		t.Fatalf("tail across rotations: %q %v", tail, err)
	}
	var total int64
	for _, name := range []string{path, path + ".1", path + ".2"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	if total > c.logMaxBytes*int64(c.logFiles) {
		t.Fatalf("retention used %d bytes, target is %d", total, c.logMaxBytes*int64(c.logFiles))
	}
	// Lowering retention applies even when the active file is below target.
	c.logFiles = 2
	rotate()
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Fatalf("old retention not pruned: %v", err)
	}
	if err := c.removeLogs("demo"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(c.logDirectory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("delete left log files behind: %v %v", entries, err)
	}
}

// TestLogRotationFailure checks that a failed archive installation never
// truncates the active file and that unrelated files are left untouched.
func TestLogRotationFailure(t *testing.T) {
	c := &Containerd{logDirectory: t.TempDir(), logMaxBytes: 4, logFiles: 2}
	path := c.logPath("demo")
	if err := os.WriteFile(path, []byte("keep-me"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".1", 0700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(c.logDirectory, "not-a-container.txt")
	if err := os.WriteFile(foreign, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.rotateLogs(context.Background()); err == nil || !strings.Contains(err.Error(), "rotate demo") {
		t.Fatalf("rotation failure not surfaced: %v", err)
	}
	for name, want := range map[string]string{path: "keep-me", foreign: "unchanged"} {
		data, err := os.ReadFile(name)
		if err != nil || string(data) != want {
			t.Fatalf("%s damaged after failed rotation: %q %v", name, data, err)
		}
	}
	pending, err := filepath.Glob(filepath.Join(c.logDirectory, ".log-rotate-*"))
	if err != nil || len(pending) != 0 {
		t.Fatalf("temporary snapshots leaked: %v %v", pending, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.rotateLogs(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation ignored: %v", err)
	}
}
