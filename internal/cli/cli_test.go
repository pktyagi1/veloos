package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func TestServerAndSessionBoundaries(t *testing.T) {
	for _, value := range []string{
		"http://example.com:8080", "http://127.0.0.1",
		"http://127.0.0.1:0", "http://127.0.0.1:65536", "http://admin:secret@localhost:8080",
		"http://localhost:8080/api", "http://localhost:8080/?x=1", "http://localhost:8080/#fragment",
	} {
		if _, err := validateServer(value); err == nil {
			t.Errorf("accepted server %q", value)
		}
	}
	for _, value := range []string{"http://127.0.0.1:8080", "http://localhost:18080", "http://[::1]:8080/", "https://127.0.0.1:8080", "https://console.example.com:8443"} {
		if _, err := validateServer(value); err != nil {
			t.Errorf("rejected server %q: %v", value, err)
		}
	}

	path := filepath.Join(t.TempDir(), "private", "session.json")
	session := savedSession{Server: "https://console.example.com:8443", Cookie: "token", CSRF: "csrf", Expires: time.Now().Add(time.Hour), CACertPath: "/etc/veloos/private-ca.pem"}
	if err := saveSession(path, session); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session mode: info=%v err=%v", info, err)
	}
	loaded, err := loadSession(path)
	if err != nil || loaded.Cookie != session.Cookie || loaded.Server != session.Server || loaded.CACertPath != session.CACertPath {
		t.Fatalf("load session=%+v err=%v", loaded, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(path); err == nil {
		t.Fatal("accepted publicly readable session")
	}
	link := filepath.Join(t.TempDir(), "linked.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(link); err == nil {
		t.Fatal("accepted symlink session")
	}
}

func TestClientRefusesRedirectAndReportsFailures(t *testing.T) {
	var redirected bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected = true
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		case "/conflict":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"message":"detach volume first"}}`))
		case "/expired":
			w.WriteHeader(http.StatusUnauthorized)
		case "/broken":
			_, _ = w.Write([]byte(`not JSON`))
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/auth/login":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid username or password"}}`))
		}
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{Cookie: "private-token", CSRF: "private-csrf"})
	defer client.http.CloseIdleConnections()
	for _, test := range []struct{ path, message string }{
		{"/redirect", "307"}, {"/conflict", "detach volume first"},
		{"/expired", "veloctl login"}, {"/broken", "decode API response"},
		{"/empty", "no content"},
		{"/api/v1/auth/login", "invalid username or password"},
	} {
		var result json.RawMessage
		if _, err := client.request(context.Background(), "GET", test.path, nil, &result); err == nil || !strings.Contains(err.Error(), test.message) {
			t.Errorf("%s returned %v", test.path, err)
		}
	}
	if redirected {
		t.Fatal("client followed redirect with credentials")
	}
}

// TestLogFollowRotation checks cursor propagation and the user-visible warning
// rather than relying on offset-vs-file-size detection.
func TestLogFollowRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			if r.URL.Query().Get("offset") != "-1" {
				t.Error("initial log request did not ask for a tail")
			}
			_, _ = io.WriteString(w, `{"data":"old\n","next_offset":4,"generation":"before"}`)
		case 2:
			if r.URL.Query().Get("offset") != "4" || r.URL.Query().Get("generation") != "before" {
				t.Errorf("missing rotation cursor: %s", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"data":"new\n","next_offset":4,"generation":"after","truncated":true}`)
		default:
			if r.URL.Query().Get("generation") != "after" {
				t.Errorf("stale generation: %s", r.URL.RawQuery)
			}
			w.WriteHeader(http.StatusGone) // end this otherwise unbounded follow
		}
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	var output, warnings bytes.Buffer
	c := command{client: client, out: &output, errOut: &warnings}
	err := c.logs(ctx, "/api/v1/containers/demo", true)
	if err == nil || !strings.Contains(err.Error(), "410") || output.String() != "old\nnew\n" || !strings.Contains(warnings.String(), "rotated or truncated") {
		t.Fatalf("follow: output=%q warnings=%q err=%v", output.String(), warnings.String(), err)
	}
}

func TestCommandFlagsAndHelp(t *testing.T) {
	if hasHelp([]string{"create", "web", "--image", "--help"}) ||
		hasHelp([]string{"run", "web", "--", "--help"}) ||
		!hasHelp([]string{"login", "--password-stdin", "--help"}) {
		t.Fatal("help parsing confused option values with help flags")
	}
	fs := flag.NewFlagSet("example", flag.ContinueOnError)
	image := fs.String("image", "", "")
	stop := fs.Bool("stop", false, "")
	if err := parseFlags(fs, []string{"web", "--image", "busybox", "--stop", "--", "--help"}); err != nil {
		t.Fatal(err)
	}
	if *image != "busybox" || !*stop || strings.Join(fs.Args(), ",") != "web,--help" {
		t.Fatalf("image=%q stop=%t args=%v", *image, *stop, fs.Args())
	}
	for _, args := range [][]string{
		{"--help"}, {"container"}, {"network"}, {"volumes"}, {"host"},
		{"image"},
		{"container", "--help"}, {"container", "create", "--help"}, {"apply", "--help"},
		{"network", "update", "--help"}, {"volume", "resize", "--help"}, {"host", "--help"}, {"login", "--help"},
	} {
		var output bytes.Buffer
		if err := Run(context.Background(), args, strings.NewReader(""), &output, &output); err != nil || !strings.Contains(output.String(), "Usage:") {
			t.Errorf("help %v: err=%v output=%q", args, err, output.String())
		}
	}
	// The version must not need a session file, a server or a login.
	for _, args := range [][]string{{"version"}, {"--session-file", "/nonexistent/session.json", "--version"}} {
		var output bytes.Buffer
		if err := Run(context.Background(), args, strings.NewReader(""), &output, &output); err != nil || output.String() != "veloctl dev\n" {
			t.Errorf("version %v: err=%v output=%q", args, err, output.String())
		}
	}
}

func TestStorageAndPublishParsing(t *testing.T) {
	for _, test := range []struct {
		value    string
		readOnly bool
		selinux  string
	}{
		{"type=volume,source=data,target=/data", false, ""},
		{"type=host_path,source=/srv/data,target=/data", true, ""},
		{"type=host_path,source=/srv/data,target=/data,read_only=false", false, ""},
		{"type=volume,source=data,target=/data,selinux=private", false, runtime.SELinuxPrivate},
		{"type=host_path,source=/srv/data,target=/data,selinux=shared", true, runtime.SELinuxShared},
	} {
		mount, err := parseMount(test.value)
		if err != nil || mount.ReadOnly != test.readOnly || mount.SELinux != test.selinux {
			t.Fatalf("mount=%+v err=%v", mount, err)
		}
	}
	for _, value := range []string{
		"type=volume,source=data,source=other,target=/data", "type=volume,readonly=true",
		"type=host_path,read_only=yes", "type=volume\nsource=data", "type=volume,source=data,target=/data,selinux=automatic",
	} {
		if _, err := parseMount(value); err == nil {
			t.Errorf("accepted mount %q", value)
		}
	}
	port, err := parsePort("127.0.0.1:8080:80/udp")
	if err != nil || port.HostPort != 8080 || port.ContainerPort != 80 || port.Protocol != "udp" || port.HostIP != "127.0.0.1" {
		t.Fatalf("port=%+v err=%v", port, err)
	}
	for _, value := range []string{"0:80", "65536:80", "a:80", "8080", "8080:80/", "8080:80/sctp", "bad:8080:80", "8080:80/tcp/udp"} {
		if _, err := parsePort(value); err == nil {
			t.Errorf("accepted port %q", value)
		}
	}
}

func TestJSONConfigurationInputAndOutput(t *testing.T) {
	for _, value := range []string{`null`, `[]`, `{"extra":true}`, `{} {}`, strings.Repeat(" ", 32*1024+1)} {
		c := &command{in: strings.NewReader(value)}
		var result struct{ Name string }
		if err := c.readFile("-", &result); err == nil {
			t.Errorf("accepted malformed configuration %q", value[:min(len(value), 50)])
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"volumes":[{"name":"pending","status":"deletion-pending","size_mib":32,"used_bytes":0,"available_bytes":0,"attached_to":[]}]}`))
	}))
	defer server.Close()
	var output bytes.Buffer
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	c := &command{client: client, out: &output, output: "table"}
	if err := c.read(context.Background(), "/volumes", "volumes"); err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(output.String())
	if len(fields) != 12 || strings.Join(fields[9:], ",") != "-,-,-" {
		t.Fatalf("unavailable usage was shown as zero: %q", output.String())
	}
	if value := tableValue("bad\n\x1b[31m"); strings.ContainsAny(value, "\n\x1b") {
		t.Fatalf("terminal control characters survived: %q", value)
	}
}

func TestInventoryPreservesLargeByteCounts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"volumes":[{"name":"data","status":"ready","size_mib":1024,"used_bytes":123456789,"available_bytes":987654321,"attached_to":[]}]}`))
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	var output bytes.Buffer
	c := &command{client: client, out: &output, output: "table"}
	if err := c.read(context.Background(), "/volumes", "volumes"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "123456789") || !strings.Contains(output.String(), "987654321") {
		t.Fatalf("byte counts lost precision or became scientific notation: %s", output.String())
	}
}

func TestExpiredAndMismatchedSessionsDoNotConnect(t *testing.T) {
	t.Setenv("VELOOS_SERVER", "")
	path := filepath.Join(t.TempDir(), "cli", "session.json")
	for _, test := range []struct {
		expires time.Time
		server  string
		message string
	}{
		{time.Now().Add(-time.Hour), "http://127.0.0.1:8080", "expired"},
		{time.Now().Add(time.Hour), "http://127.0.0.1:8081", "another server"},
	} {
		if err := saveSession(path, savedSession{Server: "http://127.0.0.1:8080", Cookie: "token", CSRF: "csrf", Expires: test.expires}); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		err := Run(context.Background(), []string{"--session-file", path, "--server", test.server, "ps"}, strings.NewReader(""), &output, &output)
		if err == nil || !strings.Contains(err.Error(), test.message) {
			t.Fatalf("session guard returned %v", err)
		}
	}
}

func TestRunRetainsContainerWhenStartFails(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/start") {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":{"message":"unable to mount"}}`))
			return
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	client := newClient(server.URL, time.Second, savedSession{})
	defer client.http.CloseIdleConnections()
	c := &command{client: client, out: &bytes.Buffer{}, errOut: &bytes.Buffer{}}
	err := c.container(context.Background(), []string{"run", "web", "--image", "busybox"})
	if err == nil || !strings.Contains(err.Error(), "created but could not be started") || len(methods) != 2 {
		t.Fatalf("requests=%v err=%v", methods, err)
	}
	for _, method := range methods {
		if strings.HasPrefix(method, "DELETE") {
			t.Fatal("failed run deleted a container")
		}
	}
}

func TestUnknownFlagsAndNames(t *testing.T) {
	for _, args := range [][]string{{"--unknown"}, {"--image"}} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.String("image", "", "")
		if err := parseFlags(fs, args); err == nil || errors.Is(err, flag.ErrHelp) {
			t.Errorf("accepted %v", args)
		}
	}
	for _, name := range []string{"..", ".", "../web", "web/logs", "web?x"} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		if err := fs.Parse([]string{name}); err != nil {
			t.Fatal(err)
		}
		if _, err := nameArgument(fs); err == nil {
			t.Errorf("accepted path-like name %q", name)
		}
	}
}
