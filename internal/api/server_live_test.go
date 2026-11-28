// These opt-in tests exercise the API against a real containerd daemon and
// real host networking (bridges, nftables). Each test creates uniquely named containers, checks their
// behaviour, and removes them again, even when an assertion fails.
package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/selinux/go-selinux"
	"github.com/pktyagi1/veloos/internal/runtime"
)

const liveImage = "docker.io/library/busybox:1.37"

// liveEnvironment is what every live test needs: a real engine (with the
// supervisor running), the HTTP handler, and a signed-in session.
type liveEnvironment struct {
	engine  *runtime.Containerd
	handler http.Handler
	cookie  *http.Cookie
	csrf    string

	stopSupervisor func() // set by startSupervisor
	namespace      string // empty for the original live environment
}

// context keeps isolated live-test requests in their own containerd namespace.
func (e *liveEnvironment) context(ctx context.Context) context.Context {
	if e.namespace == "" {
		return ctx
	}
	return namespaces.WithNamespace(ctx, e.namespace)
}

// startSupervisor runs the supervisor like velod does.
func (e *liveEnvironment) startSupervisor() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.engine.Supervise(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	e.stopSupervisor = func() {
		cancel()
		<-done
	}
}

// restartSupervisor simulates velod being stopped and started again.
func (e *liveEnvironment) restartSupervisor() {
	e.stopSupervisor()
	e.startSupervisor()
}

// newLiveEnvironment is skipped unless an administrator explicitly supplies a
// containerd socket. Unlike the fake-runtime tests, it pulls and starts real
// images, so it needs root and registry access.
func newLiveEnvironment(t *testing.T) *liveEnvironment {
	t.Helper()
	socket := os.Getenv("VELOOS_TEST_CONTAINERD_SOCKET")
	if socket == "" {
		t.Skip("set VELOOS_TEST_CONTAINERD_SOCKET to run the real containerd tests")
	}
	if !filepath.IsAbs(socket) {
		t.Fatal("VELOOS_TEST_CONTAINERD_SOCKET must be an absolute path")
	}
	network, err := runtime.NewNetwork(runtime.DefaultNetworkConfig())
	if err != nil {
		t.Fatalf("prepare network: %v", err)
	}
	engine, err := runtime.New(runtime.Config{
		Socket: socket, LogDirectory: t.TempDir(), StateDirectory: t.TempDir(), Network: network,
		NetworkFile: filepath.Join(t.TempDir(), "networks.json"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run the supervisor like velod does, and stop it before closing the client.
	live := &liveEnvironment{engine: engine}
	live.startSupervisor()
	t.Cleanup(func() {
		live.stopSupervisor()
		if err := engine.Close(); err != nil {
			t.Errorf("close containerd client: %v", err)
		}
	})

	versionContext, versionCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer versionCancel()
	version, err := engine.Version(versionContext)
	if err != nil {
		t.Fatalf("connect to containerd: %v", err)
	}
	t.Logf("connected to containerd %s", version)

	handler := testHandler(t, engine, io.Discard)
	cookie, csrf := signIn(t, handler)
	live.handler, live.cookie, live.csrf = handler, cookie, csrf
	return live
}

// newLiveStorageEnvironment uses a private containerd namespace and no
// supervisor. It must not restart real VeloOS containers or change the host's
// existing network isolation rules just to test storage.
func newLiveStorageEnvironment(t *testing.T) *liveEnvironment {
	t.Helper()
	socket := os.Getenv("VELOOS_TEST_CONTAINERD_SOCKET")
	if socket == "" {
		t.Skip("set VELOOS_TEST_CONTAINERD_SOCKET to run the real containerd tests")
	}
	if !filepath.IsAbs(socket) {
		t.Fatal("VELOOS_TEST_CONTAINERD_SOCKET must be an absolute path")
	}
	if os.Geteuid() != 0 {
		t.Fatal("live storage test requires root")
	}

	namespace := uniqueID("veloos-storage-test")
	connection, err := client.New(socket, client.WithDefaultNamespace(namespace))
	if err != nil {
		t.Fatalf("connect to containerd: %v", err)
	}
	ctx := namespaces.WithNamespace(context.Background(), namespace)
	if err := connection.NamespaceService().Create(ctx, namespace, nil); err != nil {
		_ = connection.Close()
		t.Fatalf("create isolated containerd namespace: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		// Deleting test image records synchronously releases only this
		// namespace's references; images used by other namespaces remain.
		records, err := connection.ImageService().List(cleanup)
		if err != nil {
			t.Errorf("list test images for cleanup: %v", err)
		} else {
			for _, image := range records {
				if err := connection.ImageService().Delete(cleanup, image.Name, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
					t.Errorf("delete test image %s: %v", image.Name, err)
				}
			}
		}
		if err := connection.NamespaceService().Delete(cleanup, namespace); err != nil && !errdefs.IsNotFound(err) {
			t.Errorf("delete test namespace %s: %v", namespace, err)
		}
		if err := connection.Close(); err != nil {
			t.Errorf("close test namespace client: %v", err)
		}
	})

	engine, err := runtime.New(runtime.Config{
		Socket: socket, LogDirectory: t.TempDir(), StateDirectory: t.TempDir(),
		NetworkFile: filepath.Join(t.TempDir(), "networks.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Errorf("close containerd client: %v", err)
		}
	})

	live := &liveEnvironment{engine: engine, namespace: namespace}
	handler := testHandler(t, engine, io.Discard)
	live.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(live.context(r.Context())))
	})
	live.cookie, live.csrf = signIn(t, live.handler)
	return live
}

// uniqueID returns a container name that cannot clash with real workloads.
func uniqueID(prefix string) string {
	return prefix + "-" + strings.ToLower(rand.Text())
}

// create creates a container through the API and registers a cleanup that
// stops and deletes it when the test ends.
func (e *liveEnvironment) create(t *testing.T, input runtime.CreateRequest) {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	response := request(e.handler, http.MethodPost, "/api/v1/containers", string(body), e.cookie, e.csrf)
	if response.Code != http.StatusNoContent {
		t.Fatalf("create container: status=%d body=%s", response.Code, response.Body.String())
	}
	t.Logf("created test container %s", input.ID)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(e.context(context.Background()), 30*time.Second)
		defer cancel()
		if err := e.engine.Stop(ctx, input.ID, runtime.StopOptions{Force: true}); err != nil && !errdefs.IsFailedPrecondition(err) && !errdefs.IsNotFound(err) {
			t.Errorf("stop %s during cleanup: %v", input.ID, err)
		}
		if err := e.engine.Delete(ctx, input.ID); err != nil && !errdefs.IsNotFound(err) {
			t.Errorf("delete %s during cleanup: %v", input.ID, err)
		}
	})
}

// action calls start/stop/delete and checks the HTTP status.
func (e *liveEnvironment) action(t *testing.T, method, path string, want int) {
	t.Helper()
	response := request(e.handler, method, path, "", e.cookie, e.csrf)
	if response.Code != want {
		t.Fatalf("%s %s: status=%d body=%s", method, path, response.Code, response.Body.String())
	}
}

// waitFor polls check until it returns true or the timeout passes. Real
// containers start asynchronously, so fixed sleeps would make tests flaky.
func waitFor(t *testing.T, timeout time.Duration, what string, check func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, detail := check()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last state: %s", what, detail)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// logs returns the container's current log output.
func (e *liveEnvironment) logs(t *testing.T, id string) string {
	t.Helper()
	response := request(e.handler, http.MethodGet, "/api/v1/containers/"+id+"/logs", "", e.cookie, "")
	if response.Code != http.StatusOK {
		t.Fatalf("read container logs: status=%d body=%s", response.Code, response.Body.String())
	}
	var output struct {
		Logs string `json:"logs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &output); err != nil {
		t.Fatal(err)
	}
	return output.Logs
}

// TestLiveContainerdLifecycle checks create, start, logs, stop and delete,
// including the CSRF and "cannot delete while running" rules.
func TestLiveContainerdLifecycle(t *testing.T) {
	live := newLiveEnvironment(t)
	id := uniqueID("veloos-live")
	path := "/api/v1/containers/" + id
	live.create(t, runtime.CreateRequest{
		ID:    id,
		Image: liveImage,
		Args:  []string{"/bin/sh", "-c", "echo VeloOS-live-marker; exec sleep 120"},
	})

	item, found := liveContainer(t, live.handler, live.cookie, id)
	if !found || item.Status != "created" || item.PID != 0 || item.Network != runtime.DefaultNetwork {
		t.Fatalf("new container: found=%v item=%+v", found, item)
	}
	response := request(live.handler, http.MethodPost, path+"/start", "", live.cookie, "")
	if response.Code != http.StatusForbidden {
		t.Fatalf("start without CSRF: status=%d body=%s", response.Code, response.Body.String())
	}
	live.action(t, http.MethodPost, path+"/start", http.StatusNoContent)
	item, found = liveContainer(t, live.handler, live.cookie, id)
	if !found || item.Status != "running" || item.PID == 0 || item.IP == "" {
		t.Fatalf("running container: found=%v item=%+v", found, item)
	}
	t.Logf("started task with PID %d and IP %s", item.PID, item.IP)

	live.action(t, http.MethodDelete, path, http.StatusConflict)
	waitFor(t, 10*time.Second, "log marker", func() (bool, string) {
		output := live.logs(t, id)
		return strings.Contains(output, "VeloOS-live-marker"), output
	})

	live.action(t, http.MethodPost, path+"/stop", http.StatusNoContent)
	item, found = liveContainer(t, live.handler, live.cookie, id)
	if !found || item.Status != "created" || item.PID != 0 || item.IP != "" {
		t.Fatalf("stopped container: found=%v item=%+v", found, item)
	}
	live.action(t, http.MethodDelete, path, http.StatusNoContent)
	if item, found = liveContainer(t, live.handler, live.cookie, id); found {
		t.Fatalf("deleted container still listed: %+v", item)
	}
}

// TestLiveNetworkingAndRestart checks environment variables, a published port
// served from inside a container, port conflict detection, DNS/internet access
// (informational), and the on-failure restart policy.
func TestLiveNetworkingAndRestart(t *testing.T) {
	live := newLiveEnvironment(t)

	// Find free ports by letting the kernel pick them: one published on
	// 127.0.0.1 only, one on every host address.
	freePort := func() uint16 {
		listener, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return uint16(listener.Addr().(*net.TCPAddr).Port)
	}
	hostPort, publicPort := freePort(), freePort()

	// ---- A web server reachable through a published port -----------------
	web := uniqueID("veloos-web")
	greeting := "hello-" + strings.ToLower(rand.Text())
	live.create(t, runtime.CreateRequest{
		ID:    web,
		Image: liveImage,
		Env:   map[string]string{"GREETING": greeting},
		Args: []string{"/bin/sh", "-c", `mkdir -p /www && echo "$GREETING" > /www/index.html
if wget -q -T 5 -O /dev/null http://example.com; then echo OUTBOUND-OK; else echo OUTBOUND-FAILED; fi
exec httpd -f -p 80 -h /www`},
		Settings: runtime.Settings{Ports: []runtime.PortMapping{{HostPort: hostPort, ContainerPort: 80, HostIP: "127.0.0.1"}, {HostPort: publicPort, ContainerPort: 80}}},
	})

	// A second container cannot claim the same host port.
	body, _ := json.Marshal(runtime.CreateRequest{ID: uniqueID("veloos-clash"), Image: liveImage,
		Settings: runtime.Settings{Ports: []runtime.PortMapping{{HostPort: hostPort, ContainerPort: 80}}}})
	if response := request(live.handler, http.MethodPost, "/api/v1/containers", string(body), live.cookie, live.csrf); response.Code != http.StatusConflict {
		t.Fatalf("duplicate host port: status=%d body=%s", response.Code, response.Body.String())
	}

	live.action(t, http.MethodPost, "/api/v1/containers/"+web+"/start", http.StatusNoContent)
	item, _ := liveContainer(t, live.handler, live.cookie, web)
	if !strings.HasPrefix(item.IP, "10.42.0.") {
		t.Fatalf("unexpected container IP: %+v", item)
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/", hostPort)
	client := &http.Client{Timeout: 2 * time.Second}
	waitFor(t, 15*time.Second, "published port to answer", func() (bool, string) {
		response, err := client.Get(url)
		if err != nil {
			return false, err.Error()
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return strings.TrimSpace(string(data)) == greeting, string(data)
	})
	t.Logf("published port %d served the container's page", hostPort)

	// The port published on all addresses also answers on the host's LAN
	// address (DNAT in prerouting/output, not only for 127.0.0.1).
	if hostIP := firstHostAddress(t); hostIP != "" {
		waitFor(t, 15*time.Second, "published port on "+hostIP, func() (bool, string) {
			response, err := client.Get(fmt.Sprintf("http://%s:%d/", hostIP, publicPort))
			if err != nil {
				return false, err.Error()
			}
			defer response.Body.Close()
			data, _ := io.ReadAll(response.Body)
			return strings.TrimSpace(string(data)) == greeting, string(data)
		})
		t.Logf("published port %d answered on host address %s", publicPort, hostIP)
	}

	// ---- Self-repair --------------------------------------------------------
	// Another program (a firewalld reload, "nft flush ruleset") removes the
	// table; the supervisor must notice and restore it within a few passes.
	if output, err := exec.Command("nft", "delete", "table", "ip", "veloos").CombinedOutput(); err != nil {
		t.Fatalf("delete firewall table: %v %s", err, output)
	}
	waitFor(t, 15*time.Second, "supervisor to restore the firewall table", func() (bool, string) {
		response, err := client.Get(url)
		if err != nil {
			return false, err.Error()
		}
		response.Body.Close()
		return true, ""
	})
	t.Log("supervisor restored the deleted firewall table")

	// ---- Isolation between NAT networks ----------------------------------
	// A container on another network must not reach web directly, but may
	// use web's published port like any other client of the host.
	isolated := "iso" + strings.ToLower(rand.Text()[:6])
	networkBody := `{"name":"` + isolated + `","driver":"nat","subnet":"10.42.213.0/24"}`
	if response := request(live.handler, http.MethodPost, "/api/v1/networks", networkBody, live.cookie, live.csrf); response.Code/100 != 2 {
		t.Fatalf("create network: status=%d body=%s", response.Code, response.Body.String())
	}
	t.Cleanup(func() { // registered first, so it runs after the probe is deleted
		if response := request(live.handler, http.MethodDelete, "/api/v1/networks/"+isolated, "", live.cookie, live.csrf); response.Code/100 != 2 {
			t.Errorf("delete network: status=%d body=%s", response.Code, response.Body.String())
		}
	})
	probe := uniqueID("veloos-probe")
	live.create(t, runtime.CreateRequest{
		ID:    probe,
		Image: liveImage,
		Args: []string{"/bin/sh", "-c", fmt.Sprintf(`if wget -q -T 3 -O - http://%s/; then echo DIRECT-OPEN; else echo DIRECT-BLOCKED; fi
if wget -q -T 5 -O - http://10.42.213.1:%d/; then echo PUBLISHED-OK; else echo PUBLISHED-FAILED; fi`, item.IP, publicPort)},
		Settings: runtime.Settings{Network: isolated},
	})
	live.action(t, http.MethodPost, "/api/v1/containers/"+probe+"/start", http.StatusNoContent)
	waitFor(t, 30*time.Second, "isolation probe to finish", func() (bool, string) {
		output := live.logs(t, probe)
		return strings.Contains(output, "PUBLISHED-"), output
	})
	if output := live.logs(t, probe); !strings.Contains(output, "DIRECT-BLOCKED") || !strings.Contains(output, "PUBLISHED-OK") {
		t.Fatalf("isolation probe output:\n%s", output)
	}
	t.Log("other network: direct access blocked, published port reachable")

	// Outbound access depends on the host's internet connection, so it is
	// reported rather than required.
	waitFor(t, 15*time.Second, "outbound check to finish", func() (bool, string) {
		output := live.logs(t, web)
		return strings.Contains(output, "OUTBOUND-"), output
	})
	if output := live.logs(t, web); strings.Contains(output, "OUTBOUND-OK") {
		t.Log("container reached the internet by name (DNS and NAT work)")
	} else {
		t.Log("container could not reach example.com; check the host's internet connection")
	}

	live.action(t, http.MethodPost, "/api/v1/containers/"+web+"/stop", http.StatusNoContent)
	if _, err := client.Get(url); err == nil {
		t.Fatal("published port still answers after stop")
	}
	assertNoNATRules(t, web)

	// ---- A crashing container with restart: on-failure -------------------
	crash := uniqueID("veloos-crash")
	live.create(t, runtime.CreateRequest{
		ID:       crash,
		Image:    liveImage,
		Args:     []string{"/bin/sh", "-c", "echo crashed; exit 3"},
		Settings: runtime.Settings{Network: runtime.NetworkNone, Restart: runtime.RestartOnFailure},
	})
	live.action(t, http.MethodPost, "/api/v1/containers/"+crash+"/start", http.StatusNoContent)
	waitFor(t, 30*time.Second, "automatic restarts", func() (bool, string) {
		item, _ := liveContainer(t, live.handler, live.cookie, crash)
		return item.Restarts >= 2, fmt.Sprintf("%+v", item)
	})
	t.Log("supervisor restarted the failing container")

	// Stopping cancels the policy: no more restarts afterwards.
	live.action(t, http.MethodPost, "/api/v1/containers/"+crash+"/stop", http.StatusNoContent)
	item, _ = liveContainer(t, live.handler, live.cookie, crash)
	if item.Desired != "stopped" || item.Restarts != 0 {
		t.Fatalf("stopped crash container: %+v", item)
	}
	time.Sleep(5 * time.Second)
	if item, _ = liveContainer(t, live.handler, live.cookie, crash); item.Status == "running" || item.Restarts != 0 {
		t.Fatalf("container restarted after a manual stop: %+v", item)
	}
}

// TestLiveRestartPoliciesAfterVelodRestart checks the one difference between
// "always" and "unless-stopped": what happens to a container that the user
// stopped when velod starts again.
func TestLiveRestartPoliciesAfterVelodRestart(t *testing.T) {
	live := newLiveEnvironment(t)

	// A shell that exits quickly on SIGTERM, so Stop does not need SIGKILL.
	idle := []string{"/bin/sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"}
	newIdle := func(prefix, policy string) string {
		id := uniqueID(prefix)
		live.create(t, runtime.CreateRequest{ID: id, Image: liveImage, Args: idle,
			Settings: runtime.Settings{Network: runtime.NetworkNone, Restart: policy}})
		return id
	}
	always := newIdle("veloos-always", runtime.RestartAlways)
	unless := newIdle("veloos-unless", runtime.RestartUnlessStopped)
	neverStarted := newIdle("veloos-never", runtime.RestartAlways)

	for _, id := range []string{always, unless} {
		live.action(t, http.MethodPost, "/api/v1/containers/"+id+"/start", http.StatusNoContent)
		live.action(t, http.MethodPost, "/api/v1/containers/"+id+"/stop", http.StatusNoContent)
	}

	live.restartSupervisor()
	waitFor(t, 30*time.Second, "always container to start after velod restart", func() (bool, string) {
		item, _ := liveContainer(t, live.handler, live.cookie, always)
		return item.Status == "running" && item.Desired == "running", fmt.Sprintf("%+v", item)
	})
	t.Log("always: the manually stopped container started again")

	// Give the supervisor several passes to (wrongly) start the others.
	time.Sleep(10 * time.Second)
	for _, id := range []string{unless, neverStarted} {
		if item, _ := liveContainer(t, live.handler, live.cookie, id); item.Status == "running" || item.Desired != "stopped" {
			t.Fatalf("%s started after velod restart: %+v", id, item)
		}
	}
	t.Log("unless-stopped and never-started containers stayed stopped")
}

// liveContainer finds only the test's own container, without assuming the
// namespace is empty or modifying any existing workloads.
func liveContainer(t *testing.T, handler http.Handler, cookie *http.Cookie, id string) (runtime.Container, bool) {
	t.Helper()
	response := request(handler, http.MethodGet, "/api/v1/containers", "", cookie, "")
	if response.Code != http.StatusOK {
		t.Fatalf("list containers: status=%d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Containers []runtime.Container `json:"containers"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, item := range result.Containers {
		if item.ID == id {
			return item, true
		}
	}
	return runtime.Container{}, false
}

// assertNoNATRules fails if VeloOS's firewall table still mentions the
// container. Every published-port rule carries the container name in its
// comment, so a leftover rule means Detach did not clean up completely.
func assertNoNATRules(t *testing.T, id string) {
	t.Helper()
	output, err := exec.Command("nft", "list", "table", "ip", "veloos").CombinedOutput()
	if err != nil {
		t.Logf("skipping NAT rule check: nft failed: %v %s", err, output)
		return
	}
	if strings.Contains(string(output), id) {
		t.Fatalf("NAT rules for %s were left behind after stop:\n%s", id, output)
	}
}

// firstHostAddress returns a non-loopback IPv4 address of this host that is
// not on a VeloOS bridge, or "" if there is none.
func firstHostAddress(t *testing.T) string {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range interfaces {
		if link.Flags&net.FlagUp == 0 || link.Flags&net.FlagLoopback != 0 || strings.HasPrefix(link.Name, "velo") || strings.HasPrefix(link.Name, "veth") {
			continue
		}
		addresses, _ := link.Addrs()
		for _, address := range addresses {
			if ipNet, ok := address.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				return ipNet.IP.String()
			}
		}
	}
	return ""
}

// TestLiveEditAndPowerOperations checks the console's "Edit settings" and
// power actions on a real container:
//   - limits and the restart policy change on a running container without a
//     restart (and the kernel's cgroup really gets the new memory limit);
//   - a change that needs a restart is refused unless allowed, then applied
//     by restarting;
//   - "Power off" ends a slow graceful shutdown at once, and a second
//     click on "Shut down" during it is a clear 409, not a queued duplicate;
//   - Restart powers a stopped container on.
func TestLiveEditAndPowerOperations(t *testing.T) {
	live := newLiveEnvironment(t)
	id := uniqueID("veloos-edit")
	path := "/api/v1/containers/" + id
	// A shell loop as process 1 ignores SIGTERM: a graceful stop takes the
	// full grace period unless it is forced. That is the case we test.
	command := []string{"sh", "-c", "while true; do sleep 1; done"}
	live.create(t, runtime.CreateRequest{ID: id, Image: liveImage, Args: command, Env: map[string]string{"MODE": "one"}})
	live.action(t, http.MethodPost, path+"/start", http.StatusNoContent)

	inspect := func() runtime.ContainerDetails {
		t.Helper()
		response := request(live.handler, http.MethodGet, path, "", live.cookie, "")
		if response.Code != http.StatusOK {
			t.Fatalf("inspect: status=%d body=%s", response.Code, response.Body.String())
		}

		var details runtime.ContainerDetails
		if err := json.Unmarshal(response.Body.Bytes(), &details); err != nil {
			t.Fatal(err)
		}
		return details
	}
	update := func(request_ runtime.UpdateRequest, want int) runtime.UpdateResult {
		t.Helper()
		body, err := json.Marshal(request_)
		if err != nil {
			t.Fatal(err)
		}
		response := request(live.handler, http.MethodPut, path, string(body), live.cookie, live.csrf)
		if response.Code != want {
			t.Fatalf("update: status=%d want=%d body=%s", response.Code, want, response.Body.String())
		}
		var result runtime.UpdateResult
		if want == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}

	details := inspect()
	if strings.Join(details.Args, " ") != strings.Join(command, " ") || details.Env["MODE"] != "one" || len(details.Env) != 1 {
		t.Fatalf("inspect shows the wrong user settings: args=%q env=%v", details.Args, details.Env)
	}
	firstPID := details.PID

	// 1. Live changes: memory, CPU and restart policy; same process keeps running.
	edit := runtime.UpdateRequest{Args: details.Args, Env: details.Env, Settings: details.Settings}
	edit.MemoryMiB = 200
	edit.CPUs = 0.5
	edit.Restart = runtime.RestartAlways
	result := update(edit, http.StatusOK)
	if !result.AppliedLive || result.Restarted || len(result.Changed) != 3 {
		t.Fatalf("live update result=%+v", result)
	}
	if after := inspect(); after.PID != firstPID || after.MemoryMiB != 200 || after.Restart != runtime.RestartAlways {
		t.Fatalf("after live update: pid %d->%d settings=%+v", firstPID, after.PID, after.Settings)
	}
	if limit := cgroupFile(t, firstPID, "memory.max"); limit != fmt.Sprint(200*1024*1024) {
		t.Fatalf("cgroup memory.max=%q, want %d", limit, 200*1024*1024)
	}

	// 2. An environment change needs a restart: refused without permission.
	edit.Env = map[string]string{"MODE": "two"}
	update(edit, http.StatusConflict)
	edit.RestartIfNeeded = true
	result = update(edit, http.StatusOK)
	if !result.Restarted {
		t.Fatalf("env update result=%+v", result)
	}
	details = inspect()
	if details.Env["MODE"] != "two" || details.Status != "running" || details.PID == firstPID {
		t.Fatalf("after restart update: env=%v status=%s pid=%d", details.Env, details.Status, details.PID)
	}

	// 3. Graceful shut down (slow) + Power off (immediate).
	edit.Restart = runtime.RestartNo // so nothing restarts it behind our back
	edit.RestartIfNeeded = false
	update(edit, http.StatusOK)
	started := time.Now()
	stopped := make(chan int, 1)
	go func() {
		stopped <- request(live.handler, http.MethodPost, path+"/stop", "", live.cookie, live.csrf).Code
	}()
	waitFor(t, 5*time.Second, "operation stopping", func() (bool, string) {
		item, _ := liveContainer(t, live.handler, live.cookie, id)
		return item.Operation == "stopping", item.Operation
	})
	live.action(t, http.MethodPost, path+"/stop", http.StatusConflict) // a double click
	live.action(t, http.MethodPost, path+"/kill", http.StatusNoContent)
	if code := <-stopped; code != http.StatusNoContent {
		t.Fatalf("graceful stop finished with status %d", code)
	}
	if elapsed := time.Since(started); elapsed > 8*time.Second {
		t.Fatalf("power off did not shorten the shutdown: took %s", elapsed)
	}
	if item, _ := liveContainer(t, live.handler, live.cookie, id); item.Status == "running" || item.Operation != "" {
		t.Fatalf("after power off: %+v", item)
	}

	// 4. Restart powers a stopped container on.
	live.action(t, http.MethodPost, path+"/restart", http.StatusNoContent)
	if item, _ := liveContainer(t, live.handler, live.cookie, id); item.Status != "running" {
		t.Fatalf("after restart: %+v", item)
	}
	live.action(t, http.MethodPost, path+"/kill", http.StatusNoContent)
}

// cgroupFile reads one file of a process's cgroup (cgroup v2), e.g. memory.max.
func cgroupFile(t *testing.T, pid uint32, name string) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		t.Fatal(err)
	}
	// cgroup v2 has a single line "0::/path/of/the/group".
	group := strings.TrimSpace(strings.TrimPrefix(string(data), "0::"))
	value, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", group, name))
	if err != nil {
		t.Skipf("cannot read cgroup %s (cgroup v1?): %v", name, err)
	}
	return strings.TrimSpace(string(value))
}

// TestLiveStorageMappings verifies the actual container mounts, hard capacity,
// persistence across restart and deletion, and safe growth of an unused volume.
func TestLiveStorageMappings(t *testing.T) {
	live := newLiveStorageEnvironment(t)
	ctx, cancel := context.WithTimeout(live.context(context.Background()), 5*time.Minute)
	defer cancel()

	volumeName := uniqueID("data")
	if err := live.engine.CreateVolume(ctx, runtime.VolumeSpec{Name: volumeName, SizeMiB: 32}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(live.context(context.Background()), 30*time.Second)
		defer cancel()
		if err := live.engine.DeleteVolume(cleanup, volumeName); err != nil && !errdefs.IsNotFound(err) {
			t.Errorf("delete test volume: %v", err)
		}
	})

	readOnlyFolder := t.TempDir()
	writableFolder := t.TempDir()
	hostFile := filepath.Join(readOnlyFolder, "seed.txt")
	if err := os.WriteFile(hostFile, []byte("persistent storage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mounts := []runtime.VolumeMount{
		{Type: "volume", Source: volumeName, Target: "/data", SELinux: runtime.SELinuxPrivate},
		{Type: "host_path", Source: readOnlyFolder, Target: "/host-ro", ReadOnly: true, SELinux: runtime.SELinuxPrivate},
		{Type: "host_path", Source: writableFolder, Target: "/host-rw", SELinux: runtime.SELinuxPrivate},
	}

	firstID := uniqueID("storage-writer")
	live.create(t, runtime.CreateRequest{
		ID: firstID, Image: liveImage,
		Args: []string{"sh", "-c", `set -eu
if [ -f /data/marker ]; then
  echo "restart-data:$(cat /data/marker)"
else
  cat /host-ro/seed.txt > /data/marker
fi
if (echo changed > /host-ro/seed.txt) 2>/dev/null; then
  echo "unexpected write to read-only host folder"; exit 1
fi
echo host-read-only
echo writable > /host-rw/result.txt
if dd if=/dev/zero of=/data/fill bs=1048576 count=40 2>/dev/null; then
  echo "managed volume exceeded its capacity"; exit 1
fi
rm /data/fill
echo capacity-enforced
trap 'exit 0' TERM
while true; do sleep 1 & wait $!; done`},
		Settings: runtime.Settings{Network: runtime.NetworkNone, Mounts: mounts},
	})
	firstPath := "/api/v1/containers/" + firstID
	live.action(t, http.MethodPost, firstPath+"/start", http.StatusNoContent)
	waitFor(t, 30*time.Second, "container to validate its storage mappings", func() (bool, string) {
		logs := live.logs(t, firstID)
		return strings.Contains(logs, "host-read-only") && strings.Contains(logs, "capacity-enforced"), logs
	})
	if data, err := os.ReadFile(hostFile); err != nil || string(data) != "persistent storage\n" {
		t.Fatalf("read-only host file changed: data=%q error=%v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(writableFolder, "result.txt")); err != nil || string(data) != "writable\n" {
		t.Fatalf("writable host folder did not receive container data: data=%q error=%v", data, err)
	}

	live.action(t, http.MethodPost, firstPath+"/restart", http.StatusNoContent)
	waitFor(t, 30*time.Second, "restarted container to read its original data", func() (bool, string) {
		logs := live.logs(t, firstID)
		return strings.Contains(logs, "restart-data:persistent storage") &&
			strings.Count(logs, "capacity-enforced") >= 2, logs
	})
	live.action(t, http.MethodPost, firstPath+"/stop", http.StatusNoContent)
	if err := live.engine.ResizeVolume(ctx, volumeName, 64); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("resize while referenced by a stopped container returned %v, want failed-precondition", err)
	}
	if err := live.engine.DeleteVolume(ctx, volumeName); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("delete while referenced by a stopped container returned %v, want failed-precondition", err)
	}
	if err := live.engine.Delete(ctx, firstID); err != nil {
		t.Fatalf("delete writer container: %v", err)
	}
	if err := live.engine.ResizeVolume(ctx, volumeName, 64); err != nil {
		t.Fatalf("grow unused volume: %v", err)
	}
	volumes, err := live.engine.ListVolumes(ctx)
	if err != nil || len(volumes) != 1 || volumes[0].SizeMiB != 64 {
		t.Fatalf("grown volume inventory=%+v error=%v", volumes, err)
	}

	secondID := uniqueID("storage-reader")
	live.create(t, runtime.CreateRequest{
		ID: secondID, Image: liveImage,
		Args: []string{"sh", "-c", `set -eu
cat /data/marker
dd if=/dev/zero of=/data/grown-fill bs=1048576 count=40 2>/dev/null
rm /data/grown-fill
echo grown-capacity-verified
if dd if=/dev/zero of=/data/grown-fill bs=1048576 count=72 2>/dev/null; then
  echo "grown volume exceeded its capacity"; exit 1
fi
rm /data/grown-fill
echo grown-limit-enforced`},
		Settings: runtime.Settings{Network: runtime.NetworkNone, Mounts: []runtime.VolumeMount{
			{Type: "volume", Source: volumeName, Target: "/data", SELinux: runtime.SELinuxPrivate},
		}},
	})
	live.action(t, http.MethodPost, "/api/v1/containers/"+secondID+"/start", http.StatusNoContent)
	waitFor(t, 30*time.Second, "new container to read data and verify the grown capacity", func() (bool, string) {
		logs := live.logs(t, secondID)
		return strings.Contains(logs, "persistent storage") &&
			strings.Contains(logs, "grown-capacity-verified") &&
			strings.Contains(logs, "grown-limit-enforced"), logs
	})
}

// TestLiveSELinuxLabelsAndMountModes verifies process labels, private file
// labels, shared-volume access and their actual on-disk MCS levels.
func TestLiveSELinuxLabelsAndMountModes(t *testing.T) {
	if !selinux.GetEnabled() || selinux.EnforceMode() != selinux.Enforcing {
		t.Skip("requires SELinux enforcing mode and the container SELinux policy")
	}
	live := newLiveStorageEnvironment(t)
	ctx, cancel := context.WithTimeout(live.context(context.Background()), 5*time.Minute)
	defer cancel()

	legacyPath := t.TempDir()
	legacyLabel, err := selinux.FileLabel(legacyPath)
	if err != nil {
		t.Fatalf("read legacy source label: %v", err)
	}
	legacyID := uniqueID("selinux-legacy")
	live.create(t, runtime.CreateRequest{
		ID: legacyID, Image: liveImage,
		Settings: runtime.Settings{Network: runtime.NetworkNone, Mounts: []runtime.VolumeMount{
			{Type: "host_path", Source: legacyPath, Target: "/legacy"},
		}},
	})
	if err := live.engine.Start(ctx, legacyID); !errdefs.IsFailedPrecondition(err) ||
		!strings.Contains(err.Error(), "needs selinux") {
		t.Fatalf("legacy mount start error=%v, want explicit SELinux policy requirement", err)
	}
	if after, err := selinux.FileLabel(legacyPath); err != nil || after != legacyLabel {
		t.Fatalf("legacy source label changed without opt-in: before=%q after=%q error=%v", legacyLabel, after, err)
	}

	privatePath := t.TempDir()
	privateID := uniqueID("selinux-private")
	live.create(t, runtime.CreateRequest{
		ID: privateID, Image: liveImage,
		Args: []string{"sh", "-c", `set -eu
echo private > /private/created
echo private-ready
trap 'exit 0' TERM
while true; do sleep 1 & wait $!; done`},
		Settings: runtime.Settings{Network: runtime.NetworkNone, Mounts: []runtime.VolumeMount{
			{Type: "host_path", Source: privatePath, Target: "/private", SELinux: runtime.SELinuxPrivate},
		}},
	})
	live.action(t, http.MethodPost, "/api/v1/containers/"+privateID+"/start", http.StatusNoContent)
	waitFor(t, 30*time.Second, "private SELinux container write", func() (bool, string) {
		logs := live.logs(t, privateID)
		return strings.Contains(logs, "private-ready"), logs
	})
	privateDetails, err := live.engine.Inspect(ctx, privateID)
	if err != nil {
		t.Fatal(err)
	}
	privateProcessLabel, err := selinux.PidLabel(int(privateDetails.PID))
	if err != nil {
		t.Fatalf("read private process label: %v", err)
	}
	privateProcessContext, err := selinux.NewContext(privateProcessLabel)
	if err != nil {
		t.Fatalf("parse private process label %q: %v", privateProcessLabel, err)
	}
	privateFileLabel, err := selinux.FileLabel(filepath.Join(privatePath, "created"))
	if err != nil {
		t.Fatalf("read private file label: %v", err)
	}
	privateFileContext, err := selinux.NewContext(privateFileLabel)
	if err != nil {
		t.Fatalf("parse private file label %q: %v", privateFileLabel, err)
	}
	if privateProcessContext["type"] != "container_t" || privateFileContext["type"] != "container_file_t" ||
		privateProcessContext["level"] == "" || privateProcessContext["level"] != privateFileContext["level"] {
		t.Fatalf("private process/file labels do not share the container MCS level: process=%q file=%q", privateProcessLabel, privateFileLabel)
	}

	sharedPath := t.TempDir()
	sharedIDs := []string{uniqueID("selinux-shared-a"), uniqueID("selinux-shared-b")}
	for index, id := range sharedIDs {
		live.create(t, runtime.CreateRequest{
			ID: id, Image: liveImage,
			Args: []string{"sh", "-c", fmt.Sprintf(`set -eu
echo shared > /shared/container-%d
echo shared-ready-%d
trap 'exit 0' TERM
while true; do sleep 1 & wait $!; done`, index, index)},
			Settings: runtime.Settings{Network: runtime.NetworkNone, Mounts: []runtime.VolumeMount{
				{Type: "host_path", Source: sharedPath, Target: "/shared", SELinux: runtime.SELinuxShared},
			}},
		})
		live.action(t, http.MethodPost, "/api/v1/containers/"+id+"/start", http.StatusNoContent)
	}
	processLabels := make([]string, 0, len(sharedIDs))
	for index, id := range sharedIDs {
		waitFor(t, 30*time.Second, "shared SELinux container write", func() (bool, string) {
			logs := live.logs(t, id)
			return strings.Contains(logs, fmt.Sprintf("shared-ready-%d", index)), logs
		})
		details, err := live.engine.Inspect(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		processLabel, err := selinux.PidLabel(int(details.PID))
		if err != nil {
			t.Fatalf("read shared process label: %v", err)
		}
		processLabels = append(processLabels, processLabel)
	}
	sharedFileLabel, err := selinux.FileLabel(filepath.Join(sharedPath, "container-0"))
	if err != nil {
		t.Fatalf("read shared file label: %v", err)
	}
	sharedFileContext, err := selinux.NewContext(sharedFileLabel)
	if err != nil {
		t.Fatalf("parse shared file label %q: %v", sharedFileLabel, err)
	}
	if processLabels[0] == processLabels[1] || sharedFileContext["level"] != "s0" {
		t.Fatalf("shared file/process labels are unexpected: processes=%v file=%q", processLabels, sharedFileLabel)
	}
}
