// Opt-in check against a real containerd. A private containerd namespace,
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

// TestLiveInterruptedDeleteRecovery reproduces a crash inside
// client.WithSnapshotCleanup: the snapshot is gone, the container record is
// not. Startup recovery and the supervisor must finish such deletions.
func TestLiveInterruptedDeleteRecovery(t *testing.T) {
	socket := os.Getenv("VELOOS_TEST_CONTAINERD_SOCKET")
	if socket == "" {
		t.Skip("set VELOOS_TEST_CONTAINERD_SOCKET to test interrupted container deletion")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(socket) {
		t.Fatal("live deletion test needs root and an absolute containerd socket path")
	}
	namespace := "veloos-deletetest-" + strings.ToLower(rand.Text()[:8])
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), namespace), 2*time.Minute)
	defer cancel()
	config := Config{Socket: socket, LogDirectory: t.TempDir(), StateDirectory: t.TempDir()}
	c, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.client.NamespaceService().Create(ctx, namespace, nil); err != nil {
		t.Fatal(err)
	}
	const image = "docker.io/library/busybox:1.37"
	ids := []string{"interrupted-startup", "interrupted-supervisor"}
	defer func() {
		cleanup, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), namespace), 30*time.Second)
		defer cancel()
		for _, id := range ids {
			if err := c.Delete(cleanup, id); err != nil && !errdefs.IsNotFound(err) {
				t.Error(err)
			}
		}
		if err := c.client.ImageService().Delete(cleanup, image, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
			t.Error(err)
		}
		if err := c.client.NamespaceService().Delete(cleanup, namespace); err != nil {
			t.Error(err)
		}
	}()

	// interrupt leaves a container as a crash inside Delete does: marked, its
	// snapshot removed and its record, logs and generated files still present.
	interrupt := func(id string) {
		t.Helper()
		if err := c.Create(ctx, CreateRequest{ID: id, Image: image, Settings: Settings{Network: NetworkNone}, Args: []string{"true"}}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.logPath(id), []byte("old-generation\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.writeGeneratedFile(id, "hosts", containerHosts(id, "")); err != nil {
			t.Fatal(err)
		}
		container, err := c.client.LoadContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.setLabels(ctx, container, map[string]string{deletingLabel: "true"}); err != nil {
			t.Fatal(err)
		}
		info, err := container.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.client.SnapshotService(info.Snapshotter).Remove(ctx, info.SnapshotKey); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(id string) {
		t.Helper()
		if _, err := c.client.LoadContainer(ctx, id); !errdefs.IsNotFound(err) {
			t.Fatalf("%s still exists after recovery: %v", id, err)
		}
		for _, path := range []string{c.logPath(id), c.containerStateDirectory(id)} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s was left behind: %v", path, err)
			}
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	interrupt(ids[0])
	if err := c.Start(ctx, ids[0]); err == nil {
		t.Fatal("a container without its snapshot started")
	}
	restarted, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restarted.RecoverInterruptedDeletions(ctx, logger)
	gone(ids[0])

	// If startup recovery could not finish, the supervisor does.
	interrupt(ids[1])
	container, err := restarted.client.LoadContainer(ctx, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	restarted.mutation.Lock()
	err = restarted.reconcile(ctx, container, time.Now(), logger)
	restarted.mutation.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	gone(ids[1])
	t.Log("interrupted deletions without a snapshot were finished by startup recovery and by the supervisor")
}
