package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pktyagi1/veloos/internal/runtime"
)

const validAppManifest = `apiVersion: veloos.io/v1
kind: App
metadata:
  name: shop
spec:
  services:
    - name: web
      image: nginx:1.27
      command: ["nginx", "-g", "daemon off;"]
      env:
        MODE: "production"
      network: default
      ports:
        - "127.0.0.1:8080:80/tcp"
      mounts:
        - type: host_path
          source: /srv/shop-config
          target: /etc/shop
      restart: unless-stopped
      memory_mib: 256
      cpus: 0.5
      pids_limit: 64
`

func TestParseAppManifestAndValidation(t *testing.T) {
	manifest, err := parseAppManifest([]byte(validAppManifest))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Metadata.Name != "shop" || len(manifest.Spec.Services) != 1 {
		t.Fatalf("manifest: %+v", manifest)
	}
	request, err := manifest.Spec.Services[0].createRequest("shop", "shop-web")
	if err != nil {
		t.Fatal(err)
	}
	if request.ID != "shop-web" || request.App != "shop" || request.Image != "nginx:1.27" ||
		!reflect.DeepEqual(request.Args, []string{"nginx", "-g", "daemon off;"}) ||
		request.Env["MODE"] != "production" || request.MemoryMiB != 256 ||
		request.CPUs != 0.5 || request.PidsLimit != 64 || request.Restart != runtime.RestartUnlessStopped ||
		len(request.Ports) != 1 || request.Ports[0].HostIP != "127.0.0.1" ||
		len(request.Mounts) != 1 || !request.Mounts[0].ReadOnly {
		t.Fatalf("request: %+v", request)
	}
	withSELinux := strings.Replace(validAppManifest, "target: /etc/shop", "target: /etc/shop\n          selinux: shared", 1)
	manifest, err = parseAppManifest([]byte(withSELinux))
	if err != nil {
		t.Fatal(err)
	}
	request, err = manifest.Spec.Services[0].createRequest("shop", "shop-web")
	if err != nil || len(request.Mounts) != 1 || request.Mounts[0].SELinux != runtime.SELinuxShared {
		t.Fatalf("App mount SELinux policy=%+v error=%v", request.Mounts, err)
	}
	if err := validateAppManifest(manifest); err != nil {
		t.Fatalf("valid SELinux App manifest rejected: %v", err)
	}
	invalidSELinux, err := parseAppManifest([]byte(strings.Replace(withSELinux, "selinux: shared", "selinux: automatic", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateAppManifest(invalidSELinux); err == nil {
		t.Fatal("invalid App mount SELinux policy passed validation")
	}

	for _, test := range []struct {
		name string
		data string
	}{
		{"wrong api version", strings.Replace(validAppManifest, "veloos.io/v1", "veloos.io/v2", 1)},
		{"unknown field", strings.Replace(validAppManifest, "memory_mib: 256", "memory_mib: 256\n      memroy_mib: 128", 1)},
		{"multiple documents", validAppManifest + "---\nkind: App\n"},
		{"duplicate service", strings.Replace(validAppManifest,
			"    - name: web\n      image: nginx:1.27", "    - name: web\n      image: nginx:1.27\n    - name: web\n      image: nginx:1.27", 1)},
		{"invalid generated ID", strings.Replace(validAppManifest, "name: shop", "name: shop_", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseAppManifest([]byte(test.data)); err == nil {
				t.Fatal("invalid app manifest was accepted")
			}
		})
	}
	invalidService, err := parseAppManifest([]byte(strings.Replace(validAppManifest,
		"127.0.0.1:8080:80/tcp", "8080:0", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateAppManifest(invalidService); err == nil {
		t.Fatal("invalid service configuration passed validation")
	}
	if _, err := parseAppManifest([]byte(strings.Repeat("x", 32*1024+1))); err == nil {
		t.Fatal("oversized manifest was accepted")
	}
}

type fakeAppContainer struct {
	request runtime.CreateRequest
	status  string
}

func TestApplyCreatesUpdatesAndReplacesServices(t *testing.T) {
	containers := map[string]fakeAppContainer{}
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/containers/")
			container, ok := containers[id]
			if !ok {
				http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
				return
			}
			normalizedImage := container.request.Image
			if !strings.Contains(normalizedImage, "/") {
				normalizedImage = "docker.io/library/" + normalizedImage
			}
			details := runtime.ContainerDetails{
				Container: runtime.Container{
					ID: id, App: container.request.App, Image: normalizedImage,
					ImageReference: container.request.Image, Status: container.status, Settings: container.request.Settings,
				},
				Args: container.request.Args, Env: container.request.Env,
			}
			_ = json.NewEncoder(w).Encode(details)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/containers":
			var request runtime.CreateRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			calls = append(calls, "create:"+request.ID)
			containers[request.ID] = fakeAppContainer{request: request, status: "created"}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/containers/"), "/start")
			calls = append(calls, "start:"+id)
			container := containers[id]
			container.status = "running"
			containers[id] = container
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/containers/"), "/stop")
			calls = append(calls, "stop:"+id)
			container := containers[id]
			container.status = "stopped"
			containers[id] = container
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/containers/")
			var update runtime.UpdateRequest
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Error(err)
			}
			calls = append(calls, "update:"+id)
			container := containers[id]
			container.request.Args, container.request.Env, container.request.Settings = update.Args, update.Env, update.Settings
			containers[id] = container
			_ = json.NewEncoder(w).Encode(runtime.UpdateResult{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images/pull":
			var request runtime.ImageRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			calls = append(calls, "pull:"+request.Reference)
			_ = json.NewEncoder(w).Encode(runtime.ImageInfo{Name: request.Reference})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/containers/")
			calls = append(calls, "delete:"+id)
			delete(containers, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, fmt.Sprintf("unexpected request %s %s", r.Method, r.URL.Path), http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	var output strings.Builder
	c := &command{client: client, in: strings.NewReader(validAppManifest), out: &output, output: "table"}

	if err := c.apply(context.Background(), []string{"-f", "-"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"create:shop-web", "start:shop-web"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("first apply calls=%v want=%v", calls, want)
	}
	if !strings.Contains(output.String(), "created shop-web: running") {
		t.Fatalf("apply output: %q", output.String())
	}

	calls = nil
	output.Reset()
	c.in = strings.NewReader(validAppManifest)
	if err := c.apply(context.Background(), []string{"-f", "-"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"update:shop-web"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("idempotent apply calls=%v want=%v", calls, want)
	}

	changedImage := strings.Replace(validAppManifest, "nginx:1.27", "nginx:1.28", 1)
	c.in = strings.NewReader(changedImage)
	if err := c.apply(context.Background(), []string{"-f", "-"}); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("image change error: %v", err)
	}
	if got := calls[len(calls)-1]; got != "update:shop-web" {
		t.Fatalf("image mismatch mutated container: %v", calls)
	}

	calls = nil
	c.in = strings.NewReader(changedImage)
	if err := c.apply(context.Background(), []string{"-f", "-", "--replace"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"pull:nginx:1.28", "stop:shop-web", "delete:shop-web", "create:shop-web", "start:shop-web"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("replace calls=%v want=%v", calls, want)
	}
}

func TestApplyReportsPartialDeployment(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/containers":
			var request runtime.CreateRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			calls = append(calls, "create:"+request.ID)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/containers/"), "/start")
			calls = append(calls, "start:"+id)
			if id == "shop-api" {
				http.Error(w, `{"error":{"message":"network unavailable"}}`, http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	manifest := strings.Replace(validAppManifest, "      pids_limit: 64\n", "      pids_limit: 64\n    - name: api\n      image: busybox:1.37\n", 1)
	c := &command{client: client, in: strings.NewReader(manifest), out: &strings.Builder{}}
	err := c.apply(context.Background(), []string{"-f", "-"})
	if err == nil || !strings.Contains(err.Error(), "already applied: shop-web") || !strings.Contains(err.Error(), "shop-api") {
		t.Fatalf("partial apply error: %v", err)
	}
	if want := []string{"create:shop-web", "start:shop-web", "create:shop-api", "start:shop-api"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("partial calls=%v want=%v", calls, want)
	}
}

func TestApplyRequiresManifestAndKnownFlags(t *testing.T) {
	c := &command{in: strings.NewReader(""), out: &strings.Builder{}}
	if err := c.apply(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "-f FILE") {
		t.Fatalf("missing file: %v", err)
	}
	if err := c.apply(context.Background(), []string{"-f", "-", "--bogus"}); err == nil {
		t.Fatal("unknown apply option accepted")
	}
	if err := c.apply(context.Background(), []string{"-f", "-", "extra"}); err == nil {
		t.Fatal("unexpected positional argument accepted")
	}
}

func TestApplyRefusesContainerOwnedByDifferentApp(t *testing.T) {
	var mutations int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(runtime.ContainerDetails{
				Container: runtime.Container{ID: "shop-web", App: "another-app", Image: "nginx:1.27", ImageReference: "nginx:1.27", Status: "running"},
			})
			return
		}
		mutations++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	c := &command{client: client, in: strings.NewReader(validAppManifest), out: &strings.Builder{}}
	err := c.apply(context.Background(), []string{"-f", "-"})
	if err == nil || !strings.Contains(err.Error(), `belongs to app "another-app"`) || mutations != 0 {
		t.Fatalf("app ownership: err=%v mutations=%d", err, mutations)
	}
}

func TestDownRemovesOwnedServicesInReverseOrderAndKeepsVolumes(t *testing.T) {
	containers := map[string]fakeAppContainer{
		"shop-web": {request: runtime.CreateRequest{ID: "shop-web", App: "shop", Image: "nginx:1.27"}, status: "running"},
		"shop-api": {request: runtime.CreateRequest{ID: "shop-api", App: "shop", Image: "busybox:1.37"}, status: "running"},
	}
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/containers/")
			container, ok := containers[id]
			if !ok {
				http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(runtime.ContainerDetails{
				Container: runtime.Container{ID: id, App: container.request.App, Image: container.request.Image, Status: container.status},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/containers/"), "/stop")
			calls = append(calls, "stop:"+id)
			container := containers[id]
			container.status = "stopped"
			containers[id] = container
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/containers/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/containers/")
			calls = append(calls, "delete:"+id)
			delete(containers, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	manifest := strings.Replace(validAppManifest, "      pids_limit: 64\n", "      pids_limit: 64\n    - name: api\n      image: busybox:1.37\n", 1)
	var output strings.Builder
	c := &command{client: client, in: strings.NewReader(manifest), out: &output, output: "table"}
	if err := c.down(context.Background(), []string{"-f", "-"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"stop:shop-api", "delete:shop-api", "stop:shop-web", "delete:shop-web"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("down calls=%v want=%v", calls, want)
	}
	if len(containers) != 0 || !strings.Contains(output.String(), "removed shop-api: deleted") {
		t.Fatalf("down output=%q remaining=%v", output.String(), containers)
	}

	calls = nil
	c.in = strings.NewReader(manifest)
	output.Reset()
	if err := c.down(context.Background(), []string{"-f", "-"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 || !strings.Contains(output.String(), "already absent shop-web: absent") {
		t.Fatalf("idempotent down: calls=%v output=%q", calls, output.String())
	}
}
