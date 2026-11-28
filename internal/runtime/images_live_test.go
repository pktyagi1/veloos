// Opt-in image-prune test using only a private containerd namespace. It creates
// metadata records, not tasks or host networking.
package runtime

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestLiveImagePrune(t *testing.T) {
	socket := os.Getenv("VELOOS_TEST_CONTAINERD_SOCKET")
	if socket == "" {
		t.Skip("set VELOOS_TEST_CONTAINERD_SOCKET for the containerd image prune test")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(socket) {
		t.Fatal("live image prune test requires root and an absolute socket path")
	}
	name := "veloos-prune-test-" + strings.ToLower(rand.Text()[:8])
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), name), time.Minute)
	defer cancel()
	root := t.TempDir()
	engine, err := New(Config{Socket: socket, StateDirectory: root, LogDirectory: root})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := engine.client.NamespaceService().Create(ctx, name, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// engine.Close runs before Cleanup, so open a separate cleanup client.
		cleanup, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), name), time.Minute)
		defer cancel()
		c, err := New(Config{Socket: socket, StateDirectory: root, LogDirectory: root})
		if err != nil {
			t.Errorf("open cleanup client: %v", err)
			return
		}
		defer c.Close()
		if err := c.client.ContainerService().Delete(cleanup, "foreign"); err != nil && !errdefs.IsNotFound(err) {
			t.Errorf("delete test container: %v", err)
		}
		list, err := c.client.ImageService().List(cleanup)
		if err != nil {
			t.Errorf("list test images: %v", err)
		}
		for _, image := range list {
			if err := c.client.ImageService().Delete(cleanup, image.Name, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
				t.Errorf("delete test image: %v", err)
			}
		}
		if err := c.client.NamespaceService().Delete(cleanup, name); err != nil {
			t.Errorf("delete test namespace: %v", err)
		}
	})
	for _, entry := range []struct {
		name, content string
		managed       bool
	}{
		{"used", "used", false}, {"alias", "used", true},
		{"unused", "unused", true}, {"foreign-image", "foreign", false},
	} {
		labels := map[string]string{}
		if entry.managed {
			labels[imageOwnerLabel] = "true"
		}
		_, err := engine.client.ImageService().Create(ctx, images.Image{
			Name: entry.name, Labels: labels,
			Target: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromString(entry.content), Size: int64(len(entry.content))},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	spec, err := typeurl.MarshalAny(&specs.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.client.ContainerService().Create(ctx, containers.Container{
		ID: "foreign", Image: "used", Runtime: containers.RuntimeInfo{Name: "io.containerd.runc.v2"}, Spec: spec,
	}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.PruneImages(ctx)
	if err != nil || !reflect.DeepEqual(result.Deleted, []string{"unused"}) {
		t.Fatalf("prune=%+v err=%v", result, err)
	}
	remaining, err := engine.client.ImageService().List(ctx)
	if err != nil || len(remaining) != 3 {
		t.Fatalf("remaining image records=%v err=%v", remaining, err)
	}
	result, err = engine.PruneImages(ctx)
	if err != nil || len(result.Deleted) != 0 {
		t.Fatalf("repeat prune=%+v err=%v", result, err)
	}
}
