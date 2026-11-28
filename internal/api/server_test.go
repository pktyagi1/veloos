// Tests for the HTTP layer. They use fake services (testEngine, testHost) so
// no root, containerd or real containers are needed. httptest records responses
// in memory without opening a network port.
package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/pktyagi1/veloos/internal/audit"
	"github.com/pktyagi1/veloos/internal/auth"
	"github.com/pktyagi1/veloos/internal/host"
	"github.com/pktyagi1/veloos/internal/runtime"
)

// Test doubles implement the same contracts as production. They never become
// a fallback in the real daemon: an unavailable runtime remains an error there.
type testEngine struct {
	err        error
	calls      []string
	lastCreate runtime.CreateRequest
	lastUpdate runtime.UpdateRequest
	volumes    []runtime.VolumeInfo
	execMu     sync.RWMutex
	execCode   uint32
}

func (e *testEngine) Version(context.Context) (string, error) { return "2.1.4", e.err }
func (e *testEngine) List(context.Context) ([]runtime.Container, error) {
	return []runtime.Container{{ID: "demo", Image: "busybox", Status: "running"}}, e.err
}
func (e *testEngine) Create(_ context.Context, request runtime.CreateRequest) error {
	e.calls = append(e.calls, "create:"+request.ID)
	e.lastCreate = request
	return e.err
}
func (e *testEngine) Start(_ context.Context, id string) error {
	e.calls = append(e.calls, "start:"+id)
	return e.err
}
func (e *testEngine) Stop(_ context.Context, id string, options runtime.StopOptions) error {
	if options.Force {
		e.calls = append(e.calls, "kill:"+id)
	} else {
		e.calls = append(e.calls, "stop:"+id)
	}
	return e.err
}
func (e *testEngine) Restart(_ context.Context, id string) error {
	e.calls = append(e.calls, "restart:"+id)
	return e.err
}
func (e *testEngine) Inspect(_ context.Context, id string) (runtime.ContainerDetails, error) {
	app := ""
	if id == "shop-web" {
		app = "shop"
	}
	return runtime.ContainerDetails{Container: runtime.Container{ID: id, App: app, Image: "busybox", Status: "running"}, Env: map[string]string{"MODE": "test"}}, e.err
}
func (e *testEngine) Update(_ context.Context, id string, request runtime.UpdateRequest) (runtime.UpdateResult, error) {
	e.calls = append(e.calls, fmt.Sprintf("update:%s:%d", id, request.MemoryMiB))
	e.lastUpdate = request
	return runtime.UpdateResult{Changed: []string{"memory limit"}, AppliedLive: true}, e.err
}
func (e *testEngine) Delete(_ context.Context, id string) error {
	e.calls = append(e.calls, "delete:"+id)
	return e.err
}
func (e *testEngine) Logs(context.Context, string) (string, error) { return "hello\n", e.err }
func (e *testEngine) LogsFrom(_ context.Context, _ string, offset int64, _ string) (runtime.LogChunk, error) {
	if offset < 0 {
		return runtime.LogChunk{Data: "hello\n", NextOffset: 6}, e.err
	}
	return runtime.LogChunk{NextOffset: offset}, e.err
}

// cursorEngine records the cursor received through the authenticated log API.
type cursorEngine struct {
	testEngine
	generation string
}

func (e *cursorEngine) LogsFrom(_ context.Context, _ string, _ int64, generation string) (runtime.LogChunk, error) {
	e.generation = generation
	return runtime.LogChunk{Generation: "current", Truncated: true, NextOffset: 4, Data: "new\n"}, nil
}

// TestLogGenerationAPI keeps the rotation cursor additive: older offset-only
// requests work, while new followers can detect rotation without guessing.
func TestLogGenerationAPI(t *testing.T) {
	engine := &cursorEngine{}
	handler := testHandler(t, engine, io.Discard)
	cookie, _ := signIn(t, handler)
	response := request(handler, "GET", "/api/v1/containers/demo/logs?offset=2&generation=previous", "", cookie, "")
	if response.Code != http.StatusOK || engine.generation != "previous" {
		t.Fatalf("cursor not forwarded: status=%d generation=%q", response.Code, engine.generation)
	}
	var chunk runtime.LogChunk
	if err := json.Unmarshal(response.Body.Bytes(), &chunk); err != nil || chunk.Generation != "current" || !chunk.Truncated || chunk.NextOffset != 4 {
		t.Fatalf("invalid cursor response: %+v %v", chunk, err)
	}
	if response := request(handler, "GET", "/api/v1/containers/demo/logs?offset=2", "", cookie, ""); response.Code != http.StatusOK || engine.generation != "" {
		t.Fatalf("offset-only request failed: status=%d", response.Code)
	}
	for _, query := range []string{"offset=2&generation=a&generation=b", "offset=2&generation=" + strings.Repeat("x", 129)} {
		if response := request(handler, "GET", "/api/v1/containers/demo/logs?"+query, "", cookie, ""); response.Code != http.StatusBadRequest {
			t.Errorf("invalid cursor %q returned %d", query, response.Code)
		}
	}
}

func (e *testEngine) Exec(_ context.Context, _ string, args []string) (runtime.ExecResult, error) {
	e.execMu.RLock()
	code := e.execCode
	e.execMu.RUnlock()
	return runtime.ExecResult{Stdout: strings.Join(args, " ") + "\n", ExitCode: code}, e.err
}
func (e *testEngine) ExecTerminal(_ context.Context, _ string, _ []string, terminalType string, stdin io.Reader, stdout io.Writer, initial runtime.TerminalSize, resizes <-chan runtime.TerminalSize) (uint32, error) {
	e.execMu.RLock()
	code := e.execCode
	e.execMu.RUnlock()
	input, err := io.ReadAll(stdin)
	if err != nil {
		return 0, err
	}
	select {
	case initial = <-resizes:
	default:
	}
	if _, err := fmt.Fprintf(stdout, "interactive:%s %dx%d term=%s\n", input, initial.Width, initial.Height, terminalType); err != nil {
		return 0, err
	}
	return code, e.err
}
func (e *testEngine) setExecCode(code uint32) {
	e.execMu.Lock()
	e.execCode = code
	e.execMu.Unlock()
}
func (e *testEngine) ListImages(context.Context) ([]runtime.ImageInfo, error) {
	return []runtime.ImageInfo{{Name: "busybox:latest", Digest: "sha256:abc", SizeBytes: 123, Managed: true}}, e.err
}
func (e *testEngine) PullImage(_ context.Context, reference string) (runtime.ImageInfo, error) {
	e.calls = append(e.calls, "image-pull:"+reference)
	return runtime.ImageInfo{Name: reference, Digest: "sha256:abc", Managed: true}, e.err
}
func (e *testEngine) PruneImages(context.Context) (runtime.ImagePruneResult, error) {
	e.calls = append(e.calls, "image-prune")
	return runtime.ImagePruneResult{Deleted: []string{"unused:latest"}}, e.err
}
func (e *testEngine) RemoveImage(_ context.Context, reference string) error {
	e.calls = append(e.calls, "image-delete:"+reference)
	return e.err
}

func TestPruneImagesRequiresAuthCSRFAndAudit(t *testing.T) {
	engine := &testEngine{}
	var records bytes.Buffer
	handler := testHandler(t, engine, &records)
	path := "/api/v1/images/prune"
	if w := request(handler, "POST", path, "", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous prune status=%d", w.Code)
	}
	cookie, csrf := signIn(t, handler)
	if w := request(handler, "POST", path, "", cookie, ""); w.Code != http.StatusForbidden {
		t.Fatalf("prune without CSRF status=%d", w.Code)
	}
	if len(engine.calls) != 0 {
		t.Fatalf("unauthorized prune invoked runtime: %v", engine.calls)
	}
	w := request(handler, "POST", path, "", cookie, csrf)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "unused:latest") {
		t.Fatalf("prune result status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(records.String(), `"action":"image.prune"`) ||
		!strings.Contains(records.String(), `"outcome":"intent"`) || !strings.Contains(records.String(), `"outcome":"success"`) {
		t.Fatalf("prune audit missing: %s", records.String())
	}
}
func (e *testEngine) ListNetworks(context.Context) ([]runtime.NetworkInfo, error) {
	return []runtime.NetworkInfo{{NetworkSpec: runtime.NetworkSpec{Name: "default", Driver: "nat", Subnet: "10.42.0.0/24"}}}, e.err
}
func (e *testEngine) CreateNetwork(_ context.Context, spec runtime.NetworkSpec) (runtime.NetworkSpec, error) {
	e.calls = append(e.calls, "network-create:"+spec.Name)
	return spec, e.err
}
func (e *testEngine) UpdateNetwork(_ context.Context, name string, spec runtime.NetworkSpec) (runtime.NetworkSpec, error) {
	e.calls = append(e.calls, "network-update:"+name+"/"+spec.Name)
	return spec, e.err
}
func (e *testEngine) DeleteNetwork(_ context.Context, name string) error {
	e.calls = append(e.calls, "network-delete:"+name)
	return e.err
}
func (e *testEngine) HostInterfaces(context.Context) ([]runtime.HostInterface, error) {
	return []runtime.HostInterface{{Name: "eth0", Addresses: []string{"192.168.1.20/24"}, Up: true}}, e.err
}
func (e *testEngine) ListVolumes(context.Context) ([]runtime.VolumeInfo, error) {
	if e.volumes != nil {
		return e.volumes, e.err
	}
	used, available := uint64(0), uint64(32*1024*1024)
	return []runtime.VolumeInfo{{
		VolumeSpec: runtime.VolumeSpec{Name: "data", SizeMiB: 64},
		Status:     "ready", UsedBytes: &used, AvailableBytes: &available, AttachedTo: []string{},
	}}, e.err
}
func (e *testEngine) CreateVolume(_ context.Context, spec runtime.VolumeSpec) error {
	e.calls = append(e.calls, "volume-create:"+spec.Name)
	return e.err
}
func (e *testEngine) ResizeVolume(_ context.Context, name string, sizeMiB int) error {
	e.calls = append(e.calls, fmt.Sprintf("volume-resize:%s:%d", name, sizeMiB))
	return e.err
}
func (e *testEngine) DeleteVolume(_ context.Context, name string) error {
	e.calls = append(e.calls, "volume-delete:"+name)
	return e.err
}

// testHost is a fake host.Collector that always returns the same numbers.
type testHost struct{}

func (testHost) Collect() (host.Metrics, error) {
	return host.Metrics{Hostname: "test-host", MemoryTotal: 1024, MemoryAvailable: 512}, nil
}

var credentialOnce sync.Once
var testCredential auth.Credential
var credentialError error

const testPassword = "test-only-password-123"

// testHandler builds the API with the supplied engine, a fake host, and a test admin.
func testHandler(t *testing.T, engine runtime.Engine, writer io.Writer) http.Handler {
	return testHandlerWithPolicy(t, engine, writer, AccessPolicy{})
}

func testHandlerWithPolicy(t *testing.T, engine runtime.Engine, writer io.Writer, policy AccessPolicy) http.Handler {
	t.Helper()
	credentialOnce.Do(func() { testCredential, credentialError = auth.NewCredential("admin", testPassword) })
	if credentialError != nil {
		t.Fatal(credentialError)
	}
	manager, err := auth.NewManager(testCredential)
	if err != nil {
		t.Fatal(err)
	}
	return NewWithPolicy(manager, engine, testHost{}, audit.New(writer), slog.New(slog.NewTextHandler(io.Discard, nil)), policy)
}

// request sends one fake HTTP request from a loopback address and returns the recorded response.
func request(handler http.Handler, method, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Content-Type", "application/json")
	if method != http.MethodGet {
		r.Header.Set("Origin", "http://127.0.0.1:8080")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	r.Header.Set("X-CSRF-Token", csrf)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// signIn logs in as the test admin and returns the session cookie and CSRF token.
func signIn(t *testing.T, handler http.Handler) (*http.Cookie, string) {
	t.Helper()
	w := request(handler, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"`+testPassword+`"}`, nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	var session auth.Session
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("invalid cookies: %+v", cookies)
	}
	return cookies[0], session.CSRF
}

// TestProtectedContainerLifecycle walks through sign-in, create, start, stop,
// logs and delete, checking that each step needs a valid session and CSRF token.
func TestProtectedContainerLifecycle(t *testing.T) {
	engine := &testEngine{}
	var records bytes.Buffer
	handler := testHandler(t, engine, &records)
	if w := request(handler, "GET", "/api/v1/containers", "", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated inventory status=%d", w.Code)
	}
	cookie, csrf := signIn(t, handler)
	for _, endpoint := range []string{"/api/v1/host/vitals", "/api/v1/runtime", "/api/v1/containers", "/api/v1/containers/demo/logs"} {
		w := request(handler, "GET", endpoint, "", cookie, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		if endpoint == "/api/v1/runtime" && !strings.Contains(w.Body.String(), `"velod_version":"dev"`) {
			t.Fatalf("runtime status does not report the velod version: %s", w.Body.String())
		}
	}
	if w := request(handler, "POST", "/api/v1/containers/demo/start", "", cookie, ""); w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF accepted: %d", w.Code)
	}
	if len(engine.calls) != 0 {
		t.Fatal("unauthorized request reached runtime")
	}
	for _, operation := range []struct{ method, path, body string }{
		{"POST", "/api/v1/containers", `{"id":"demo","image":"docker.io/library/busybox:1.37","args":[]}`},
		{"POST", "/api/v1/containers/demo/start", ""},
		{"POST", "/api/v1/containers/demo/stop", ""},
		{"DELETE", "/api/v1/containers/demo", ""},
	} {
		w := request(handler, operation.method, operation.path, operation.body, cookie, csrf)
		if w.Code != http.StatusNoContent {
			t.Fatalf("operation=%+v status=%d body=%s", operation, w.Code, w.Body.String())
		}
	}
	if strings.Join(engine.calls, ",") != "create:demo,start:demo,stop:demo,delete:demo" {
		t.Fatalf("runtime calls=%v", engine.calls)
	}
	if !strings.Contains(records.String(), `"outcome":"intent"`) || !strings.Contains(records.String(), `"outcome":"success"`) {
		t.Fatalf("audit records missing: %s", records.String())
	}
	if w := request(handler, "POST", "/api/v1/auth/logout", "", cookie, csrf); w.Code != http.StatusNoContent {
		t.Fatalf("logout: %s", w.Body.String())
	}
	if w := request(handler, "GET", "/api/v1/auth/session", "", cookie, ""); w.Code != http.StatusUnauthorized {
		t.Fatal("revoked session accepted")
	}
}

func TestSessionManagementAPI(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	currentCookie, currentCSRF := signIn(t, handler)
	secondLogin := request(handler, http.MethodPost, "/api/v1/auth/login",
		`{"username":"admin","password":"`+testPassword+`"}`, nil, "")
	if secondLogin.Code != http.StatusOK {
		t.Fatalf("second login status=%d body=%s", secondLogin.Code, secondLogin.Body.String())
	}
	var secondSession auth.Session
	if err := json.Unmarshal(secondLogin.Body.Bytes(), &secondSession); err != nil {
		t.Fatal(err)
	}
	secondCookies := secondLogin.Result().Cookies()
	if len(secondCookies) != 1 {
		t.Fatalf("second login cookies=%v", secondCookies)
	}

	list := request(handler, http.MethodGet, "/api/v1/auth/sessions", "", currentCookie, "")
	if list.Code != http.StatusOK {
		t.Fatalf("list sessions status=%d body=%s", list.Code, list.Body.String())
	}
	var response struct {
		Sessions []auth.SessionInfo `json:"sessions"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Sessions) != 2 {
		t.Fatalf("unexpected session inventory: %+v", response.Sessions)
	}
	if strings.Contains(list.Body.String(), currentCSRF) ||
		strings.Contains(list.Body.String(), secondSession.CSRF) ||
		strings.Contains(list.Body.String(), currentCookie.Value) ||
		strings.Contains(list.Body.String(), secondCookies[0].Value) {
		t.Fatal("session inventory exposed a cookie or CSRF token")
	}

	var currentID, otherID string
	for _, session := range response.Sessions {
		if session.ID == "" {
			t.Fatal("session management ID is empty")
		}
		if session.Current {
			currentID = session.ID
		} else {
			otherID = session.ID
		}
	}
	if currentID == "" || otherID == "" {
		t.Fatalf("current session not identified uniquely: %+v", response.Sessions)
	}
	if denied := request(handler, http.MethodDelete, "/api/v1/auth/sessions/"+currentID, "", currentCookie, currentCSRF); denied.Code != http.StatusConflict {
		t.Fatalf("current session revocation status=%d body=%s", denied.Code, denied.Body.String())
	}
	if revoked := request(handler, http.MethodDelete, "/api/v1/auth/sessions/"+otherID, "", currentCookie, currentCSRF); revoked.Code != http.StatusNoContent {
		t.Fatalf("revoke other session status=%d body=%s", revoked.Code, revoked.Body.String())
	}
	if check := request(handler, http.MethodGet, "/api/v1/auth/session", "", secondCookies[0], ""); check.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session still authorized: %d", check.Code)
	}
	if check := request(handler, http.MethodGet, "/api/v1/auth/session", "", currentCookie, ""); check.Code != http.StatusOK {
		t.Fatalf("current session was revoked: %d", check.Code)
	}
	if missing := request(handler, http.MethodDelete, "/api/v1/auth/sessions/"+otherID, "", currentCookie, currentCSRF); missing.Code != http.StatusNotFound {
		t.Fatalf("repeated revocation status=%d body=%s", missing.Code, missing.Body.String())
	}
}

// TestRequestBoundaries checks the request safety rules: local clients only,
// loopback peer, local Host header, same-origin writes, and rejection of
// malformed bodies (unknown fields, bad names, extra JSON, wrong types).
func TestRequestBoundaries(t *testing.T) {
	engine := &testEngine{}
	handler := testHandler(t, engine, io.Discard)
	cookie, csrf := signIn(t, handler)
	for name, mutate := range map[string]func(*http.Request){
		"cross origin":   func(r *http.Request) { r.Header.Set("Origin", "https://attacker.example") },
		"missing origin": func(r *http.Request) { r.Header.Del("Origin") },
		"foreign host":   func(r *http.Request) { r.Host = "attacker.example:8080" },
		"remote peer":    func(r *http.Request) { r.RemoteAddr = "192.0.2.5:5555" },
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://127.0.0.1:8080/api/v1/containers/demo/start", nil)
			r.RemoteAddr = "127.0.0.1:1234"
			r.Header.Set("Origin", "http://127.0.0.1:8080")
			r.Header.Set("X-CSRF-Token", csrf)
			r.AddCookie(cookie)
			mutate(r)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	if len(engine.calls) != 0 {
		t.Fatal("blocked request reached runtime")
	}
	for _, body := range []string{
		`{"id":"demo","image":"busybox","privileged":true}`,
		`{"id":"demo","image":"busybox","mounts":[{"type":"host_path","source":"/srv/data","target":"/data","read_onyl":false}]}`,
		`{"id":"../escape","image":"busybox"}`,
		`{"id":"demo","image":"busybox"} {}`,
		`{"id":"demo","image":"busybox","args":[1]}`,
		`null`,
	} {
		if w := request(handler, "POST", "/api/v1/containers", body, cookie, csrf); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid body accepted: %s status=%d", body, w.Code)
		}
	}
}

func TestRemoteHTTPSRequiresAllowedHostAndSameOrigin(t *testing.T) {
	handler := testHandlerWithPolicy(t, &testEngine{}, io.Discard, AccessPolicy{
		AllowRemote: true, AllowedHosts: []string{"console.example", "127.0.0.1"},
	})
	cookie, csrf := signIn(t, handler)

	remoteRequest := func(method, target, host string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, nil)
		request.RemoteAddr = "192.0.2.10:4567"
		request.Host = host
		request.TLS = &tls.ConnectionState{}
		request.AddCookie(cookie)
		if method != http.MethodGet {
			request.Header.Set("Origin", "https://console.example:8443")
			request.Header.Set("X-CSRF-Token", csrf)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	if response := remoteRequest(http.MethodGet, "https://console.example:8443/api/v1/auth/session", "console.example:8443"); response.Code != http.StatusOK {
		t.Fatalf("allowed remote HTTPS request status=%d body=%s", response.Code, response.Body.String())
	} else if !strings.Contains(response.Header().Get("Content-Security-Policy"), "wss://console.example:8443") {
		t.Fatalf("CSP does not permit the same-origin secure terminal: %s", response.Header().Get("Content-Security-Policy"))
	}
	if response := remoteRequest(http.MethodGet, "https://attacker.example:8443/api/v1/auth/session", "attacker.example:8443"); response.Code != http.StatusForbidden {
		t.Fatalf("unlisted Host status=%d body=%s", response.Code, response.Body.String())
	}
	if response := remoteRequest(http.MethodPost, "https://console.example:8443/api/v1/auth/logout", "console.example:8443"); response.Code != http.StatusNoContent {
		t.Fatalf("same-origin remote logout status=%d body=%s", response.Code, response.Body.String())
	} else if cookies := response.Result().Cookies(); len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("TLS logout cookie is not Secure: %+v", cookies)
	}

	request := httptest.NewRequest(http.MethodGet, "http://console.example:8443/api/v1/auth/session", nil)
	request.RemoteAddr = "192.0.2.10:4567"
	request.Host = "console.example:8443"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("remote plaintext HTTP status=%d", response.Code)
	}
}

func TestHTTPSLoginSetsSecureCookie(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	request := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:8080/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"`+testPassword+`"}`))
	request.RemoteAddr = "127.0.0.1:1234"
	request.TLS = &tls.ConnectionState{}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://127.0.0.1:8080")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("HTTPS login status=%d body=%s", response.Code, response.Body.String())
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("HTTPS login cookie is not secure: %+v", cookies)
	}
}

func TestNormalizeAllowedHost(t *testing.T) {
	for input, expected := range map[string]string{
		"Console.Example.": "console.example",
		"127.0.0.1":        "127.0.0.1",
		"2001:0db8::1":     "2001:db8::1",
	} {
		actual, err := NormalizeAllowedHost(input)
		if err != nil || actual != expected {
			t.Errorf("NormalizeAllowedHost(%q) = %q, %v; want %q", input, actual, err, expected)
		}
	}
	for _, input := range []string{"", "console.example:443", "bad..example", "-invalid.example", "example/path"} {
		if _, err := NormalizeAllowedHost(input); err == nil {
			t.Errorf("accepted invalid allowed host %q", input)
		}
	}
}

func TestStorageMountRequestDefaults(t *testing.T) {
	engine := &testEngine{}
	handler := testHandler(t, engine, io.Discard)
	cookie, csrf := signIn(t, handler)
	body := `{"id":"demo","image":"busybox","mounts":[
		{"type":"host_path","source":"/srv/config","target":"/config"},
		{"type":"volume","source":"data","target":"/data"}
	]}`
	if w := request(handler, http.MethodPost, "/api/v1/containers", body, cookie, csrf); w.Code != http.StatusNoContent {
		t.Fatalf("create with storage mappings: status=%d body=%s", w.Code, w.Body.String())
	}
	if len(engine.lastCreate.Mounts) != 2 || !engine.lastCreate.Mounts[0].ReadOnly || engine.lastCreate.Mounts[1].ReadOnly {
		t.Fatalf("unexpected create mount defaults: %+v", engine.lastCreate.Mounts)
	}

	body = `{"mounts":[{"type":"host_path","source":"/srv/config","target":"/config","read_only":false}]}`
	if w := request(handler, http.MethodPut, "/api/v1/containers/demo", body, cookie, csrf); w.Code != http.StatusOK {
		t.Fatalf("update with writable mapping: status=%d body=%s", w.Code, w.Body.String())
	}
	if len(engine.lastUpdate.Mounts) != 1 || engine.lastUpdate.Mounts[0].ReadOnly {
		t.Fatalf("explicit writable mount lost: %+v", engine.lastUpdate.Mounts)
	}
	body = `{"mounts":[{"type":"host_path","source":"/srv/config","target":"/config","read_onyl":false}]}`
	if w := request(handler, http.MethodPut, "/api/v1/containers/demo", body, cookie, csrf); w.Code != http.StatusBadRequest {
		t.Fatalf("update accepted unknown mapping field: status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestRuntimeFailuresDoNotHideHostMetrics checks that a broken containerd gives
// a clear error while host metrics keep working.
func TestRuntimeFailuresDoNotHideHostMetrics(t *testing.T) {
	engine := &testEngine{err: errors.New("runtime offline")}
	handler := testHandler(t, engine, io.Discard)
	cookie, csrf := signIn(t, handler)
	for _, path := range []string{"/api/v1/runtime", "/api/v1/containers"} {
		w := request(handler, "GET", path, "", cookie, "")
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "runtime offline") {
			t.Fatalf("%s returned fake success: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := request(handler, "GET", "/api/v1/host/vitals", "", cookie, ""); w.Code != http.StatusOK {
		t.Fatal("runtime failure hid host metrics")
	}
	engine.err = errdefs.ErrFailedPrecondition
	if w := request(handler, "POST", "/api/v1/containers/demo/start", "", cookie, csrf); w.Code != http.StatusConflict {
		t.Fatalf("invalid runtime state status=%d", w.Code)
	}
}

type brokenAudit struct{ fail bool }

func (writer *brokenAudit) Write(data []byte) (int, error) {
	if writer.fail {
		return 0, errors.New("disk full")
	}
	return len(data), nil
}

// TestAuditFailurePreventsMutation checks that if the audit log cannot be
// written, the container action is not performed at all.
func TestAuditFailurePreventsMutation(t *testing.T) {
	engine := &testEngine{}
	writer := &brokenAudit{}
	handler := testHandler(t, engine, writer)
	cookie, csrf := signIn(t, handler)
	writer.fail = true
	w := request(handler, "POST", "/api/v1/containers/demo/start", "", cookie, csrf)
	if w.Code != http.StatusInternalServerError || len(engine.calls) != 0 {
		t.Fatalf("audit failure did not stop mutation: status=%d calls=%v", w.Code, engine.calls)
	}
}

// Every console file must be both embedded (ui/embed.go) and on the server's
// allow-list; forgetting either one breaks the console with a 404. Files that
// are not on the list, such as the tests, must stay private.
func TestConsoleAssetsAreServed(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	for _, path := range []string{"/", "/app.js", "/components.js", "/forms.js", "/networks.js", "/containers.js", "/container-form.js", "/overview.js", "/tasks.js", "/api.js", "/storage.js", "/terminal.js", "/styles.css"} {
		if w := request(handler, http.MethodGet, path, "", nil, ""); w.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", path, w.Code)
		}
	}
	if w := request(handler, http.MethodGet, "/forms.test.js", "", nil, ""); w.Code != http.StatusNotFound {
		t.Errorf("GET /forms.test.js: status %d, want 404", w.Code)
	}
}

// TestNetworkRoutes checks the network endpoints: sign-in and CSRF are
// required, bad definitions are rejected before reaching the runtime, the
// name in the URL wins, and changes are audited.
func TestNetworkRoutes(t *testing.T) {
	engine := &testEngine{}
	var records bytes.Buffer
	handler := testHandler(t, engine, &records)
	if w := request(handler, "GET", "/api/v1/networks", "", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated networks status=%d", w.Code)
	}
	cookie, csrf := signIn(t, handler)
	for _, endpoint := range []string{"/api/v1/networks", "/api/v1/host/interfaces"} {
		if w := request(handler, "GET", endpoint, "", cookie, ""); w.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
	}
	backend := `{"name":"backend","driver":"nat","subnet":"10.88.1.0/24"}`
	if w := request(handler, "POST", "/api/v1/networks", backend, cookie, ""); w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF accepted: %d", w.Code)
	}
	for _, bad := range []string{
		`{"name":"Bad","driver":"nat","subnet":"10.88.1.0/24"}`,
		`{"name":"lan","driver":"macvlan","subnet":"192.168.1.0/24"}`, // no gateway, pool or parent
		`{"name":"x","driver":"nat","subnet":"10.88.1.0/24","mtu":9000}`,
	} {
		if w := request(handler, "POST", "/api/v1/networks", bad, cookie, csrf); w.Code != http.StatusBadRequest {
			t.Fatalf("bad network %s: status=%d", bad, w.Code)
		}
	}
	for _, operation := range []struct{ method, path, body string }{
		{"POST", "/api/v1/networks", backend},
		{"PUT", "/api/v1/networks/backend", `{"driver":"nat","subnet":"10.88.2.0/24"}`},
		{"DELETE", "/api/v1/networks/backend", ""},
	} {
		if w := request(handler, operation.method, operation.path, operation.body, cookie, csrf); w.Code != http.StatusNoContent {
			t.Fatalf("operation=%+v status=%d body=%s", operation, w.Code, w.Body.String())
		}
	}
	if strings.Join(engine.calls, ",") != "network-create:backend,network-update:backend/backend,network-delete:backend" {
		t.Fatalf("runtime calls=%v", engine.calls)
	}
	if !strings.Contains(records.String(), `"action":"network.update"`) {
		t.Fatalf("audit records missing: %s", records.String())
	}
	// A network still in use is a conflict, not a server error.
	engine.err = fmt.Errorf("%w: in use", errdefs.ErrFailedPrecondition)
	if w := request(handler, "DELETE", "/api/v1/networks/backend", "", cookie, csrf); w.Code != http.StatusConflict {
		t.Fatalf("in-use delete status=%d", w.Code)
	}
}

func TestVolumeRoutes(t *testing.T) {
	engine := &testEngine{}
	var records bytes.Buffer
	handler := testHandler(t, engine, &records)
	cookie, csrf := signIn(t, handler)

	w := request(handler, "GET", "/api/v1/volumes", "", cookie, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"data"`) {
		t.Fatalf("list volumes: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := request(handler, "POST", "/api/v1/volumes", `{"name":"Bad","size_mib":64}`, cookie, csrf); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid volume accepted: status=%d", w.Code)
	}
	for _, operation := range []struct{ method, path, body string }{
		{"POST", "/api/v1/volumes", `{"name":"database","size_mib":512}`},
		{"PUT", "/api/v1/volumes/database", `{"size_mib":1024}`},
		{"DELETE", "/api/v1/volumes/database", ""},
	} {
		if w := request(handler, operation.method, operation.path, operation.body, cookie, csrf); w.Code != http.StatusNoContent {
			t.Fatalf("operation=%+v status=%d body=%s", operation, w.Code, w.Body.String())
		}
	}
	if got := strings.Join(engine.calls, ","); got != "volume-create:database,volume-resize:database:1024,volume-delete:database" {
		t.Fatalf("runtime calls=%s", got)
	}
	for _, action := range []string{"volume.create", "volume.resize", "volume.delete"} {
		if !strings.Contains(records.String(), `"action":"`+action+`"`) {
			t.Fatalf("audit record %s missing: %s", action, records.String())
		}
	}
}

func TestVolumeInventoryStatusAndUsage(t *testing.T) {
	used, available := uint64(0), uint64(123)
	engine := &testEngine{volumes: []runtime.VolumeInfo{
		{VolumeSpec: runtime.VolumeSpec{Name: "ready", SizeMiB: 32}, Status: "ready", UsedBytes: &used, AvailableBytes: &available, AttachedTo: []string{}},
		{VolumeSpec: runtime.VolumeSpec{Name: "recover", SizeMiB: 32}, Status: "recovery-required", AttachedTo: []string{}},
		{VolumeSpec: runtime.VolumeSpec{Name: "delete", SizeMiB: 32}, Status: "deletion-pending", AttachedTo: []string{}},
	}}
	handler := testHandler(t, engine, io.Discard)
	cookie, _ := signIn(t, handler)
	response := request(handler, http.MethodGet, "/api/v1/volumes", "", cookie, "")
	if response.Code != http.StatusOK {
		t.Fatalf("list volumes: status=%d body=%s", response.Code, response.Body.String())
	}
	var inventory struct {
		Volumes []struct {
			Status    string          `json:"status"`
			Used      json.RawMessage `json:"used_bytes"`
			Available json.RawMessage `json:"available_bytes"`
		} `json:"volumes"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &inventory); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Volumes) != 3 {
		t.Fatalf("inventory=%s", response.Body.String())
	}
	for index, want := range []struct{ status, used, available string }{
		{"ready", "0", "123"},
		{"recovery-required", "null", "null"},
		{"deletion-pending", "null", "null"},
	} {
		got := inventory.Volumes[index]
		if got.Status != want.status || string(got.Used) != want.used || string(got.Available) != want.available {
			t.Fatalf("volume %d: status=%q used=%s available=%s", index, got.Status, got.Used, got.Available)
		}
	}
}

// TestContainerOperationRoutes checks the routes behind the console's
// toolbar and "Edit settings" dialog: power off (kill), restart, inspect and
// update. Update answers with what changed; bad settings never reach the
// runtime; a busy container is a 409 conflict.
func TestContainerOperationRoutes(t *testing.T) {
	engine := &testEngine{}
	var records bytes.Buffer
	handler := testHandler(t, engine, &records)
	cookie, csrf := signIn(t, handler)

	for _, path := range []string{"/api/v1/containers/web/kill", "/api/v1/containers/web/restart"} {
		if w := request(handler, "POST", path, "", cookie, ""); w.Code != http.StatusForbidden {
			t.Fatalf("POST %s without CSRF: status=%d", path, w.Code)
		}
		if w := request(handler, "POST", path, "", cookie, csrf); w.Code != http.StatusNoContent {
			t.Fatalf("POST %s: status=%d body=%s", path, w.Code, w.Body.String())
		}
	}

	w := request(handler, "GET", "/api/v1/containers/web", "", cookie, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"env":{"MODE":"test"}`) {
		t.Fatalf("inspect: status=%d body=%s", w.Code, w.Body.String())
	}

	update := `{"args":[],"env":{},"network":"default","restart":"always","memory_mib":256,"cpus":0.5,"pids_limit":64,"ports":[],"restart_if_needed":true}`
	w = request(handler, "PUT", "/api/v1/containers/web", update, cookie, csrf)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"changed":["memory limit"]`) || !strings.Contains(w.Body.String(), `"applied_live":true`) {
		t.Fatalf("update: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := request(handler, "PUT", "/api/v1/containers/web", `{"memory_mib":256,"image":"evil"}`, cookie, csrf); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field accepted: status=%d", w.Code)
	}

	if got := strings.Join(engine.calls, ","); got != "kill:web,restart:web,update:web:256" {
		t.Fatalf("runtime calls=%s", got)
	}
	for _, action := range []string{"container.kill", "container.restart", "container.update"} {
		if !strings.Contains(records.String(), `"action":"`+action+`"`) {
			t.Fatalf("audit record %s missing: %s", action, records.String())
		}
	}

	engine.err = fmt.Errorf("%w: web is already stopping", errdefs.ErrFailedPrecondition)
	if w := request(handler, "POST", "/api/v1/containers/web/restart", "", cookie, csrf); w.Code != http.StatusConflict {
		t.Fatalf("busy container: status=%d, want 409", w.Code)
	}
	engine.err = fmt.Errorf("%w: no such container", errdefs.ErrNotFound)
	if w := request(handler, "GET", "/api/v1/containers/nope", "", cookie, ""); w.Code != http.StatusNotFound {
		t.Fatalf("inspect missing: status=%d, want 404", w.Code)
	}
}
