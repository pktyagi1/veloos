package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/pktyagi1/veloos/internal/cli"
)

type cancelWriter struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelWriter) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	w.cancel()
	return n, err
}

func (w *cancelWriter) WriteString(value string) (int, error) {
	return w.Write([]byte(value))
}

// Use the real authentication, Origin and CSRF middleware. Only the runtime
// is fake, so these tests need neither root nor a containerd installation.
func TestCLIAuthenticatedResourceOperations(t *testing.T) {
	t.Setenv("VELOOS_SERVER", "")
	engine := &testEngine{}
	handler := testHandler(t, engine, io.Discard)
	server := httptest.NewServer(handler)
	defer server.Close()
	session := filepath.Join(t.TempDir(), "cli", "session.json")
	run := func(input string, args ...string) string {
		t.Helper()
		var output, diagnostics bytes.Buffer
		arguments := append([]string{"--session-file", session}, args...)
		if err := cli.Run(context.Background(), arguments, strings.NewReader(input), &output, &diagnostics); err != nil {
			t.Fatalf("veloctl %v: %v; stderr=%s", args, err, diagnostics.String())
		}

		return output.String()
	}
	run(testPassword+"\n", "login", "--server", server.URL, "--password-stdin")
	output := run("", "whoami", "--output", "json")
	if strings.Contains(output, "csrf") || strings.Contains(output, testPassword) || !strings.Contains(output, `"username": "admin"`) {
		t.Fatalf("unsafe or incomplete identity output: %s", output)
	}
	data, err := os.ReadFile(session)
	if err != nil || bytes.Contains(data, []byte(testPassword)) {
		t.Fatalf("session leaked password: err=%v", err)
	}
	for _, args := range [][]string{
		{"ps"}, {"container", "inspect", "demo"}, {"logs", "demo"},
		{"networks", "ls"}, {"network", "inspect", "default"},
		{"volumes", "list"}, {"volume", "inspect", "data"},
		{"host", "info"}, {"host", "interfaces"}, {"runtime"},
	} {
		if result := run("", args...); result == "" {
			t.Fatalf("empty output for %v", args)
		}
	}
	var inventory struct {
		Containers []map[string]any `json:"containers"`
	}
	if err := json.Unmarshal([]byte(run("", "ps", "--output=json")), &inventory); err != nil || len(inventory.Containers) != 1 {
		t.Fatalf("invalid JSON inventory: %+v error=%v", inventory, err)
	}
	run("", "run", "web", "--image", "busybox", "--network", "none",
		"--memory-mib", "256", "--cpus", "0.5", "--pids-limit", "64", "--restart", "unless-stopped",
		"--env", "MODE=cli=value",
		"--mount", "type=volume,source=data,target=/data",
		"--mount", "type=host_path,source=/srv/config,target=/config", "--", "sh", "-c", "echo --server")
	if engine.lastCreate.ID != "web" || engine.lastCreate.MemoryMiB != 256 ||
		engine.lastCreate.CPUs != 0.5 || engine.lastCreate.PidsLimit != 64 || engine.lastCreate.Env["MODE"] != "cli=value" ||
		!reflect.DeepEqual(engine.lastCreate.Args, []string{"sh", "-c", "echo --server"}) ||
		len(engine.lastCreate.Mounts) != 2 || engine.lastCreate.Mounts[0].ReadOnly || !engine.lastCreate.Mounts[1].ReadOnly {
		t.Fatalf("incorrect create payload: %+v", engine.lastCreate)
	}
	run(`{"id":"file-web","image":"busybox","mounts":[{"type":"host_path","source":"/srv/config","target":"/config"}]}`, "create", "-f", "-")
	if engine.lastCreate.ID != "file-web" || !engine.lastCreate.Mounts[0].ReadOnly {
		t.Fatalf("incorrect file payload: %+v", engine.lastCreate)
	}
	run("", "create", "published-web", "--image", "busybox", "--publish", "127.0.0.1:8080:80/tcp")
	if len(engine.lastCreate.Ports) != 1 || engine.lastCreate.Ports[0].HostIP != "127.0.0.1" || engine.lastCreate.Ports[0].ContainerPort != 80 {
		t.Fatalf("incorrect port payload: %+v", engine.lastCreate)
	}
	run(`{"name":"office","driver":"ipvlan","parent":"eth0","subnet":"192.168.10.0/24","gateway":"192.168.10.1","range_start":"192.168.10.200","range_end":"192.168.10.220"}`,
		"network", "create", "-f", "-")
	run(`{"driver":"nat","subnet":"10.99.0.0/24"}`, "network", "update", "backend", "-f", "-")
	run(`{"memory_mib":512,"network":"none","args":["sleep","60"],"env":{"MODE":"test"}}`,
		"container", "update", "web", "-f", "-", "--restart-if-needed")
	if !engine.lastUpdate.RestartIfNeeded || engine.lastUpdate.MemoryMiB != 512 {
		t.Fatalf("incorrect update payload: %+v", engine.lastUpdate)
	}
	run(`apiVersion: veloos.io/v1
kind: App
metadata:
  name: shop
spec:
  services:
    - name: web
      image: busybox
      network: none
      env:
        MODE: test
`, "apply", "-f", "-")
	if !engine.lastUpdate.RestartIfNeeded || engine.lastUpdate.Network != "none" {
		t.Fatalf("app apply did not use authenticated container update: %+v", engine.lastUpdate)
	}
	engine.calls = nil
	for _, args := range [][]string{
		{"start", "web"}, {"stop", "web"}, {"kill", "web"}, {"restart", "web"}, {"rm", "web"},
		{"network", "create", "backend", "--subnet", "10.88.1.0/24"},
		{"network", "update", "backend", "--subnet", "10.88.2.0/24"},
		{"network", "rm", "backend"},
		{"volume", "create", "database", "--size-mib", "64"},
		{"volume", "resize", "database", "--size-mib", "128"},
		{"volume", "rm", "database"},
	} {
		run("", args...)
	}
	want := []string{"start:web", "stop:web", "kill:web", "restart:web", "delete:web",
		"network-create:backend", "network-update:backend/backend", "network-delete:backend",
		"volume-create:database", "volume-resize:database:128", "volume-delete:database"}
	if !reflect.DeepEqual(engine.calls, want) {
		t.Fatalf("calls=%v want=%v", engine.calls, want)
	}
	if output := run("", "images", "--output=json"); !strings.Contains(output, `"busybox:latest"`) {
		t.Fatalf("image inventory: %s", output)
	}
	if output := run("", "images"); !strings.Contains(output, "NAME") || !strings.Contains(output, "busybox:latest") {
		t.Fatalf("image table: %s", output)
	}
	if output := run("", "pull", "docker.io/library/busybox:1.37"); !strings.Contains(output, "busybox:1.37") {
		t.Fatalf("image pull: %s", output)
	}
	run("", "rmi", "docker.io/library/busybox:1.37")
	var pruneOutput, pruneErr bytes.Buffer
	if err := cli.Run(context.Background(), []string{"--session-file", session, "image", "prune"},
		strings.NewReader(""), &pruneOutput, &pruneErr); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("unconfirmed prune: output=%q error=%v", pruneOutput.String(), err)
	}
	if result := run("", "image", "prune", "--force"); !strings.Contains(result, "unused:latest") || !strings.Contains(result, "1 image") {
		t.Fatalf("prune output: %s", result)
	}
	if result := run("", "image", "prune", "-f", "--output=json"); !strings.Contains(result, `"deleted"`) || !strings.Contains(result, "unused:latest") {
		t.Fatalf("prune JSON: %s", result)
	}
	if output := run("", "exec", "demo", "--", "sh", "-c", "echo hi"); output != "sh -c echo hi\n" {
		t.Fatalf("exec output: %q", output)
	}
	var terminalOutput, terminalError bytes.Buffer
	if err := cli.Run(context.Background(), []string{"--session-file", session, "exec", "-it", "demo", "--", "/bin/sh"},
		strings.NewReader(""), &terminalOutput, &terminalError); err == nil ||
		!strings.Contains(err.Error(), "stdin and stdout to be terminals") {
		t.Fatalf("non-terminal TTY request: output=%q error=%v", terminalOutput.String(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var followed cancelWriter
	followed.cancel = cancel
	if err := cli.Run(ctx, []string{"--session-file", session, "logs", "demo", "--follow"},
		strings.NewReader(""), &followed, io.Discard); err != nil || followed.String() != "hello\n" {
		t.Fatalf("followed logs: output=%q error=%v", followed.String(), err)
	}
	engine.setExecCode(7)
	var commandOutput bytes.Buffer
	err = cli.Run(context.Background(), []string{"--session-file", session, "exec", "demo", "--", "false"},
		strings.NewReader(""), &commandOutput, &commandOutput)
	var exitError *cli.ExitError
	if !errors.As(err, &exitError) || exitError.Code != 7 || commandOutput.String() != "false\n" {
		t.Fatalf("exec exit propagation: output=%q error=%v", commandOutput.String(), err)
	}
	engine.setExecCode(0)
	if !reflect.DeepEqual(engine.calls[len(engine.calls)-4:], []string{
		"image-pull:docker.io/library/busybox:1.37", "image-delete:docker.io/library/busybox:1.37", "image-prune", "image-prune",
	}) {
		t.Fatalf("image calls=%v", engine.calls)
	}
	// A runtime refusal must remain a failing command, not a success message.
	engine.err = errdefs.ErrFailedPrecondition
	var refused bytes.Buffer
	if err := cli.Run(context.Background(), []string{"--session-file", session, "volume", "delete", "database"},
		strings.NewReader(""), &refused, &refused); err == nil || !strings.Contains(err.Error(), "409") || refused.Len() != 0 {
		t.Fatalf("runtime failure: err=%v output=%s", err, refused.String())
	}
	engine.err = nil
	run("", "logout")
	if _, err := os.Stat(session); !os.IsNotExist(err) {
		t.Fatalf("logout retained session: %v", err)
	}
	// The saved cookie was revoked on the server, not merely removed locally.
	var saved struct {
		Cookie string `json:"cookie"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if response := request(handler, http.MethodGet,
		"/api/v1/auth/session", "", &http.Cookie{Name: cookieName, Value: saved.Cookie}, ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session accepted: %d", response.Code)
	}
}

// The optional binary check exercises main's exit codes as well as the
// library. Build once outside the test; ordinary unit tests stay fast.
func TestCLIExecutableAgainstAPI(t *testing.T) {
	binary := os.Getenv("VELOOS_TEST_CLI_BINARY")
	if binary == "" {
		t.Skip("set VELOOS_TEST_CLI_BINARY to the built veloctl executable")
	}
	t.Setenv("VELOOS_SERVER", "")
	engine := &testEngine{}
	server := httptest.NewServer(testHandler(t, engine, io.Discard))
	defer server.Close()
	session := filepath.Join(t.TempDir(), "cli", "session.json")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := func(input string, args ...string) (string, string, error) {
		t.Helper()
		process := exec.CommandContext(ctx, binary, append([]string{"--session-file", session}, args...)...)
		var output, diagnostics bytes.Buffer
		process.Stdin, process.Stdout, process.Stderr = strings.NewReader(input), &output, &diagnostics
		err := process.Run()
		return output.String(), diagnostics.String(), err
	}
	if _, stderr, err := run(testPassword+"\n", "--server", server.URL, "login", "--password-stdin"); err != nil {
		t.Fatalf("binary login: %v stderr=%s", err, stderr)
	}
	stdout, stderr, err := run("", "ps", "--output=json")
	if err != nil || !json.Valid([]byte(stdout)) || !strings.Contains(stdout, `"demo"`) || stderr != "" {
		t.Fatalf("binary inventory: stdout=%s stderr=%s err=%v", stdout, stderr, err)
	}
	stdout, stderr, err = run("", "container", "create", "web", "--image", "busybox", "--unknown")
	if err == nil || stdout != "" || !strings.Contains(stderr, "unknown flag") {
		t.Fatalf("binary error exit: stdout=%s stderr=%s err=%v", stdout, stderr, err)
	}
	engine.setExecCode(7)
	stdout, stderr, err = run("", "exec", "demo", "--", "false")
	if processError, ok := err.(*exec.ExitError); !ok || processError.ExitCode() != 7 ||
		stdout != "false\n" || stderr != "" {
		t.Fatalf("binary exec exit: stdout=%s stderr=%s err=%v", stdout, stderr, err)
	}
	engine.setExecCode(0)
	stdout, stderr, err = run(`apiVersion: veloos.io/v1
kind: App
metadata:
  name: shop
spec:
  services:
    - name: web
      image: busybox
      network: none
      env:
        MODE: test
`, "apply", "-f", "-")
	if err != nil || stderr != "" || !strings.Contains(stdout, "shop-web") {
		t.Fatalf("binary app apply: stdout=%s stderr=%s err=%v", stdout, stderr, err)
	}
	if _, stderr, err := run("", "logout"); err != nil {
		t.Fatalf("binary logout: %v stderr=%s", err, stderr)
	}
}
