package runtime

import (
	"testing"

	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// TestDescribeChanges checks the change list the "Edit settings" dialog
// reports back, including that "missing" and "empty" are the same.
func TestDescribeChanges(t *testing.T) {
	old := Settings{Restart: RestartNo, Network: "default", MemoryMiB: 128, PidsLimit: 128}
	if changes := describeChanges(nil, nil, old, []string{}, map[string]string{}, old); len(changes) != 0 {
		t.Fatalf("nil and empty should be equal, got %v", changes)
	}
	updated := old
	updated.Restart = RestartAlways
	updated.MemoryMiB = 256
	updated.CPUs = 0.5
	updated.PidsLimit = 64
	updated.Network = "backend"
	updated.StaticIP = "10.88.1.200"
	updated.Ports = []PortMapping{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}
	updated.Mounts = []VolumeMount{{Type: "volume", Source: "database", Target: "/var/lib/app"}}
	got := describeChanges([]string{"sh"}, map[string]string{"A": "1"}, old, []string{"sh", "-c", "x"}, map[string]string{"A": "2"}, updated)
	want := []string{"command", "environment", "network", "static IP", "published ports", "storage mappings", "restart policy", "memory limit", "CPU limit", "process limit"}
	if len(got) != len(want) {
		t.Fatalf("changes=%v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("changes=%v, want %v", got, want)
		}
	}
}

// TestLinuxResources checks the limits sent to a running container:
// CPUs 0 means "no limit" (quota -1), 0.5 means half of each period.
func TestLinuxResources(t *testing.T) {
	unlimited := linuxResources(Settings{MemoryMiB: 128, PidsLimit: 64})
	if *unlimited.Memory.Limit != 128*1024*1024 || *unlimited.CPU.Quota != -1 || unlimited.Pids.Limit != 64 {
		t.Fatalf("unexpected resources: memory=%d quota=%d pids=%d", *unlimited.Memory.Limit, *unlimited.CPU.Quota, unlimited.Pids.Limit)
	}
	half := linuxResources(Settings{MemoryMiB: 16, CPUs: 0.5, PidsLimit: 16})
	if *half.CPU.Quota != int64(*half.CPU.Period)/2 {
		t.Fatalf("0.5 CPUs: quota=%d period=%d", *half.CPU.Quota, *half.CPU.Period)
	}
}

// TestBeginOperation checks the per-container "busy" marker that turns a
// second click into a clear 409 instead of a queued duplicate action.
func TestBeginOperation(t *testing.T) {
	c := &Containerd{operations: map[string]string{}}
	if _, err := c.beginOperation("Bad Name", OperationStopping); !errdefs.IsInvalidArgument(err) {
		t.Fatalf("invalid name: err=%v", err)
	}
	done, err := c.beginOperation("web", OperationStopping)
	if err != nil {
		t.Fatal(err)
	}
	if c.operation("web") != OperationStopping {
		t.Fatalf("operation=%q", c.operation("web"))
	}
	if _, err := c.beginOperation("web", OperationStarting); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("second operation: err=%v, want failed precondition", err)
	}
	if _, err := c.beginOperation("other", OperationStarting); err != nil {
		t.Fatalf("other containers must not be blocked: %v", err)
	}
	done()
	if c.operation("web") != "" {
		t.Fatalf("operation not cleared: %q", c.operation("web"))
	}
	if _, err := c.beginOperation("web", OperationStarting); err != nil {
		t.Fatalf("after done: %v", err)
	}
}

// TestUserChoices checks that Inspect separates what the user chose from the
// image's defaults, so "Edit settings" shows (and saves) only the user's values.
func TestUserChoices(t *testing.T) {
	config := ocispec.ImageConfig{Entrypoint: []string{"/entry"}, Cmd: []string{"serve"}, Env: []string{"LANG=C"}}
	args, env := userChoices([]string{"/entry", "serve"}, []string{"LANG=C", defaultPathEnv}, config)
	if len(args) != 0 || len(env) != 0 {
		t.Fatalf("image defaults reported as user choices: args=%q env=%v", args, env)
	}
	args, env = userChoices([]string{"sh", "-c", "x"}, []string{"LANG=de", defaultPathEnv, "MODE=a=b", "EMPTY="}, config)
	if len(args) != 3 || len(env) != 3 || env["LANG"] != "de" || env["MODE"] != "a=b" || env["EMPTY"] != "" {
		t.Fatalf("user choices lost: args=%q env=%v", args, env)
	}
	// An image with its own PATH: the default PATH is then a user choice.
	_, env = userChoices(nil, []string{"PATH=/opt", defaultPathEnv}, ocispec.ImageConfig{Env: []string{"PATH=/opt"}})
	if len(env) != 1 || env["PATH"] == "" {
		t.Fatalf("PATH handling: env=%v", env)
	}
}
