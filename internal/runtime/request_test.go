// Tests for the pure helpers added with networking and restart policies:
// request validation, settings storage, generated /etc files, restart rules
// and network configuration checks. None of them need root or containerd.
package runtime

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// validRequest returns a complete, acceptable request that each test case can
// change in one place.
func validRequest() CreateRequest {
	return CreateRequest{ID: "web", Image: "docker.io/library/nginx:1.27"}
}

func TestCreateRequestValidation(t *testing.T) {
	// A table of named cases is the usual Go way to test many inputs.
	cases := []struct {
		name   string
		change func(*CreateRequest)
		valid  bool
	}{
		{"defaults", func(*CreateRequest) {}, true},
		{"app service identity", func(r *CreateRequest) { r.App, r.ID = "shop", "shop-web" }, true},
		{"app service name mismatch", func(r *CreateRequest) { r.App, r.ID = "shop", "web" }, false},
		{"invalid app name", func(r *CreateRequest) { r.App, r.ID = "Shop", "Shop-web" }, false},
		{"full settings", func(r *CreateRequest) {
			r.Env = map[string]string{"MODE": "debug", "app.level": "2"}
			r.Restart, r.MemoryMiB, r.CPUs, r.PidsLimit = RestartOnFailure, 256, 0.5, 512
			r.Ports = []PortMapping{{HostPort: 8080, ContainerPort: 80}, {HostPort: 5353, ContainerPort: 53, Protocol: "udp", HostIP: "127.0.0.1"}}
		}, true},
		{"same port, different protocol", func(r *CreateRequest) {
			r.Ports = []PortMapping{{HostPort: 53, ContainerPort: 53}, {HostPort: 53, ContainerPort: 53, Protocol: "udp"}}
		}, true},
		{"bad env name", func(r *CreateRequest) { r.Env = map[string]string{"1BAD": "x"} }, false},
		{"env name with equals", func(r *CreateRequest) { r.Env = map[string]string{"A=B": "x"} }, false},
		{"env value with NUL", func(r *CreateRequest) { r.Env = map[string]string{"A": "x\x00y"} }, false},
		{"unknown restart", func(r *CreateRequest) { r.Restart = "sometimes" }, false},
		{"host network is not offered", func(r *CreateRequest) { r.Network = "host" }, false},
		{"badly named network", func(r *CreateRequest) { r.Network = "Office LAN" }, false},
		{"named network", func(r *CreateRequest) { r.Network = "backend" }, true},
		{"legacy bridge means default", func(r *CreateRequest) { r.Network = "bridge" }, true},
		{"static IP", func(r *CreateRequest) { r.StaticIP = "10.42.0.200" }, true},
		{"static IPv6", func(r *CreateRequest) { r.StaticIP = "fd00::5" }, false},
		{"static IP text", func(r *CreateRequest) { r.StaticIP = "web" }, false},
		{"static IP without network", func(r *CreateRequest) { r.Network, r.StaticIP = NetworkNone, "10.42.0.200" }, false},
		{"ports without network", func(r *CreateRequest) {
			r.Network, r.Ports = NetworkNone, []PortMapping{{HostPort: 80, ContainerPort: 80}}
		}, false},
		{"port zero", func(r *CreateRequest) { r.Ports = []PortMapping{{HostPort: 0, ContainerPort: 80}} }, false},
		{"bad protocol", func(r *CreateRequest) { r.Ports = []PortMapping{{HostPort: 80, ContainerPort: 80, Protocol: "sctp"}} }, false},
		{"IPv6 host IP", func(r *CreateRequest) { r.Ports = []PortMapping{{HostPort: 80, ContainerPort: 80, HostIP: "::1"}} }, false},
		{"duplicate host port", func(r *CreateRequest) {
			r.Ports = []PortMapping{{HostPort: 80, ContainerPort: 80, HostIP: "127.0.0.1"}, {HostPort: 80, ContainerPort: 81}}
		}, false},
		{"memory too small", func(r *CreateRequest) { r.MemoryMiB = 4 }, false},
		{"cpus too small", func(r *CreateRequest) { r.CPUs = 0.001 }, false},
		{"pids too large", func(r *CreateRequest) { r.PidsLimit = maxPidsLimit + 1 }, false},
	}
	for _, testCase := range cases {
		// t.Run gives each case its own name in the test output.
		t.Run(testCase.name, func(t *testing.T) {
			request := validRequest()
			testCase.change(&request)
			err := ValidateCreate(request)
			if testCase.valid && err != nil {
				t.Fatalf("rejected: %v", err)
			}
			if !testCase.valid && err == nil {
				t.Fatal("accepted an invalid request")
			}
		})
	}
}

func TestDefaultsAndSettingsLabel(t *testing.T) {
	request := validRequest()
	request.Ports = []PortMapping{{HostPort: 8080, ContainerPort: 80, HostIP: "0.0.0.0"}}
	request.Mounts = []VolumeMount{{Type: "host_path", Source: "/srv/data", Target: "/data", SELinux: SELinuxPrivate}}
	filled := request.withDefaults()
	if filled.Restart != RestartNo || filled.Network != DefaultNetwork || filled.MemoryMiB != defaultMemoryMiB || filled.PidsLimit != defaultPidsLimit {
		t.Fatalf("defaults not applied: %+v", filled.Settings)
	}
	if filled.Ports[0].Protocol != "tcp" || filled.Ports[0].HostIP != "" {
		t.Fatalf("port not normalized: %+v", filled.Ports[0])
	}
	if request.Ports[0].Protocol != "" {
		t.Fatal("withDefaults modified the caller's ports")
	}

	// Settings survive a trip through the label.
	text, err := encodeSettings(filled.Settings)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeSettings(map[string]string{settingsLabel: text})
	if err != nil || decoded.Network != DefaultNetwork || len(decoded.Ports) != 1 || decoded.Ports[0].HostPort != 8080 ||
		len(decoded.Mounts) != 1 || decoded.Mounts[0].SELinux != SELinuxPrivate {
		t.Fatalf("round trip=%+v error=%v", decoded, err)
	}

	// Containers created before settings existed were isolated.
	legacy, err := decodeSettings(map[string]string{})
	if err != nil || legacy.Network != NetworkNone || legacy.Restart != RestartNo || legacy.MemoryMiB != defaultMemoryMiB {
		t.Fatalf("legacy=%+v error=%v", legacy, err)
	}
	// Containers created before named networks stored "bridge".
	old, err := decodeSettings(map[string]string{settingsLabel: `{"network":"bridge"}`})
	if err != nil || old.Network != DefaultNetwork {
		t.Fatalf("old bridge container=%+v error=%v", old, err)
	}
	oldMount, err := decodeSettings(map[string]string{settingsLabel: `{"mounts":[{"type":"host_path","source":"/srv/old","target":"/data"}]}`})
	if err != nil || len(oldMount.Mounts) != 1 || oldMount.Mounts[0].SELinux != "" {
		t.Fatalf("legacy mount policy=%+v error=%v", oldMount.Mounts, err)
	}
	if _, err := decodeSettings(map[string]string{settingsLabel: "{broken"}); err == nil {
		t.Fatal("broken settings label accepted")
	}

	if got := envList(map[string]string{"B": "2", "A": "1"}); strings.Join(got, ",") != "A=1,B=2" {
		t.Fatalf("envList=%v", got)
	}
}

func TestGeneratedEtcFiles(t *testing.T) {
	content, ok := filterResolvConf("# comment\nnameserver 127.0.0.53\nnameserver 192.168.1.1\nsearch lan\noptions edns0 trust-ad\n")
	if !ok || content != "nameserver 192.168.1.1\nsearch lan\noptions edns0 trust-ad\n" {
		t.Fatalf("filtered=%q ok=%v", content, ok)
	}
	if _, ok := filterResolvConf("nameserver 127.0.0.53\n"); ok {
		t.Fatal("loopback-only resolv.conf reported usable")
	}

	// With no usable host file, the public fallback servers are used.
	original := hostResolvConfPaths
	t.Cleanup(func() { hostResolvConfPaths = original })
	hostResolvConfPaths = []string{filepath.Join(t.TempDir(), "missing")}
	if got := containerResolvConf(); !strings.Contains(got, "nameserver 8.8.8.8") {
		t.Fatalf("fallback=%q", got)
	}

	if hosts := containerHosts("web", "10.42.0.5"); !strings.Contains(hosts, "10.42.0.5\tweb\n") || !strings.HasPrefix(hosts, "127.0.0.1\tlocalhost") {
		t.Fatalf("hosts=%q", hosts)
	}
	if hosts := containerHosts("web", ""); !strings.Contains(hosts, "127.0.1.1\tweb\n") {
		t.Fatalf("isolated hosts=%q", hosts)
	}
}

func TestRestartRules(t *testing.T) {
	for _, testCase := range []struct {
		policy string
		exit   int64
		want   bool
	}{
		{RestartNo, 1, false},
		{RestartOnFailure, 0, false},
		{RestartOnFailure, 2, true},
		{RestartOnFailure, -1, true}, // unknown exit (e.g. after a reboot)
		{RestartAlways, 0, true},
		{RestartUnlessStopped, 0, true},
	} {
		if got := shouldRestart(testCase.policy, testCase.exit); got != testCase.want {
			t.Errorf("shouldRestart(%s, %d) = %v", testCase.policy, testCase.exit, got)
		}
	}
	if restartDelay(0) != time.Second || restartDelay(3) != 8*time.Second || restartDelay(6) != maxRestartDelay || restartDelay(100) != maxRestartDelay {
		t.Fatal("unexpected backoff delays")
	}
}

func TestResumeOnStartup(t *testing.T) {
	stoppedByUser := map[string]string{desiredLabel: desiredStopped, stoppedByUserLabel: "true"}
	neverStarted := map[string]string{desiredLabel: desiredStopped}
	running := map[string]string{desiredLabel: desiredRunning}
	for _, testCase := range []struct {
		policy string
		labels map[string]string
		want   bool
	}{
		{RestartAlways, stoppedByUser, true}, // the only case that is resumed
		{RestartUnlessStopped, stoppedByUser, false},
		{RestartOnFailure, stoppedByUser, false},
		{RestartNo, stoppedByUser, false},
		{RestartAlways, neverStarted, false},
		{RestartAlways, running, false}, // already handled by the normal pass
	} {
		if got := resumeOnStartup(testCase.policy, testCase.labels); got != testCase.want {
			t.Errorf("resumeOnStartup(%s, %v) = %v", testCase.policy, testCase.labels, got)
		}
	}
}

func TestUnavailableNetwork(t *testing.T) {
	network := UnavailableNetwork{Reason: os.ErrNotExist}
	if err := network.Ready(DriverNAT); err == nil {
		t.Fatal("unavailable network reported ready")
	}
	if repaired, err := network.Repair(context.Background()); repaired || err != nil {
		t.Fatalf("repair=%v %v", repaired, err)
	}
}

func TestHostPortProbe(t *testing.T) {
	// Occupy a free port, then check that the probe notices.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	if err := checkHostPortsFree([]PortMapping{{HostPort: port, ContainerPort: 80, Protocol: "tcp", HostIP: "127.0.0.1"}}); err == nil {
		t.Fatal("busy port reported free")
	}
	// The same number over UDP is a different port.
	if err := checkHostPortsFree([]PortMapping{{HostPort: port, ContainerPort: 80, Protocol: "udp", HostIP: "127.0.0.1"}}); err != nil {
		t.Fatalf("free UDP port reported busy: %v", err)
	}
}
