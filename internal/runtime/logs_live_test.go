// Opt-in check against a real containerd shim. A private containerd namespace,
// network "none" and temporary folders keep host workloads and networking alone.
package runtime

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
)

// TestLiveLogRotation verifies that an already-running shim continues to append
// after several rotations, and that maintenance also works after velod restarts.
func TestLiveLogRotation(t *testing.T) {
	socket := os.Getenv("VELOOS_TEST_CONTAINERD_SOCKET")
	if socket == "" {
		t.Skip("set VELOOS_TEST_CONTAINERD_SOCKET to test real shim log rotation")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(socket) {
		t.Fatal("live log test needs root and an absolute containerd socket path")
	}
	namespace := "veloos-logtest-" + strings.ToLower(rand.Text()[:8])
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), namespace), 2*time.Minute)
	defer cancel()
	config := Config{Socket: socket, LogDirectory: t.TempDir(), StateDirectory: t.TempDir(), LogMaxBytes: 4096, LogFiles: 3}
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.client.NamespaceService().Create(ctx, namespace, nil); err != nil {
		t.Fatal(err)
	}
	const image = "docker.io/library/busybox:1.37"
	const id = "log-writer"
	defer func() {
		cleanup, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), namespace), 30*time.Second)
		defer cancel()
		if err := c.Stop(cleanup, id, StopOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) && !errdefs.IsFailedPrecondition(err) {
			t.Error(err)
		}
		if err := c.Delete(cleanup, id); err != nil && !errdefs.IsNotFound(err) {
			t.Error(err)
		}
		if err := c.client.ImageService().Delete(cleanup, image, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
			t.Error(err)
		}
		if err := c.client.NamespaceService().Delete(cleanup, namespace); err != nil {
			t.Error(err)
		}
	}()
	if err := c.Create(ctx, CreateRequest{
		ID: id, Image: image, Settings: Settings{Network: NetworkNone},
		Args: []string{"sh", "-c", `i=0; while true; do printf 'entry-%080d\n' "$i"; i=$((i+1)); sleep 0.01; done`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	rotationCtx, stopRotation := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.superviseLogs(rotationCtx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() {
		stopRotation()
		<-done
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(c.logPath(id) + ".2"); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the log worker did not produce two archives")
		}
		time.Sleep(100 * time.Millisecond)
	}
	stopRotation()
	<-done
	for _, suffix := range []string{".1", ".2"} {
		info, err := os.Stat(c.logPath(id) + suffix)
		if err != nil || info.Size() != config.LogMaxBytes {
			t.Fatalf("archive %s did not meet the byte target: %v %v", suffix, info, err)
		}
	}
	before, err := c.LogsFrom(ctx, id, -1, "")
	if err != nil {
		t.Fatal(err)
	}
	// With rotation stopped, the existing shim must still be writing to the
	// original inode. Recreating the client must preserve the cursor too.
	time.Sleep(300 * time.Millisecond)
	restarted, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	chunk, err := restarted.LogsFrom(ctx, id, before.NextOffset, before.Generation)
	if err != nil || chunk.Truncated || !strings.Contains(chunk.Data, "entry-") {
		t.Fatalf("shim stopped appending or cursor changed after restart: %+v %v", chunk, err)
	}
	if err := restarted.rotateLogs(ctx); err != nil {
		t.Fatal(err)
	}
	t.Log("real shim kept writing across rotations; archives capped at 4096 bytes; client restart preserved the cursor")
}
