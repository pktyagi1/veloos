// Package api is the HTTP layer of VeloOS: it turns web requests into calls on
// the other packages and turns their results back into JSON responses.
//
// How a request flows through this package:
//
//	browser --> localOnly (security headers and access checks)
//	        --> protect   (is the user signed in? is the CSRF token right?)
//	        --> handler   (e.g. start: reads the input, calls runtime.Engine)
//	        --> respond / fail (writes a JSON answer)
//
// This package does not run containers, hash passwords or read /proc itself.
// It receives those services from main.go ("dependency injection"). Because the
// services are interfaces, tests can pass in fakes and test HTTP behavior without
// root, containerd, or real containers. This file wires routes and shared
// dependencies; middleware and resource handlers live in their own files.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/pktyagi1/veloos/internal/audit"
	"github.com/pktyagi1/veloos/internal/auth"
	"github.com/pktyagi1/veloos/internal/host"
	"github.com/pktyagi1/veloos/internal/runtime"
	buildversion "github.com/pktyagi1/veloos/internal/version"
	"github.com/pktyagi1/veloos/ui"
)

// Time limits for each kind of operation. A context with a timeout makes sure a
// stuck containerd call cannot keep a request (and its goroutine) open forever.
const (
	runtimeStatusTimeout = 3 * time.Second
	readTimeout          = 5 * time.Second  // listing containers, reading logs
	createTimeout        = 3 * time.Minute  // includes downloading the image
	lifecycleTimeout     = 30 * time.Second // start, stop, delete
	imagePullTimeout     = 10 * time.Minute
	execTimeout          = 5 * time.Minute

	// maxBodyBytes limits the size of incoming JSON so a client cannot send a
	// huge body to exhaust memory.
	maxBodyBytes = 32 * 1024
)

// Server holds the services the handlers need. It coordinates them, but the
// real rules live in each service's own package.
type Server struct {
	auth    *auth.Manager   // sign-in and sessions
	runtime runtime.Engine  // container operations (interface)
	host    host.Collector  // host metrics (interface)
	audit   *audit.Recorder // "who did what" records
	logger  *slog.Logger    // diagnostic logs for developers/operators
	access  AccessPolicy
}

// New builds the complete HTTP handler: all routes plus the security wrappers.
// main.go calls this once at startup.
func New(authentication *auth.Manager, engine runtime.Engine, collector host.Collector, recorder *audit.Recorder, logger *slog.Logger) http.Handler {
	return NewWithPolicy(authentication, engine, collector, recorder, logger, AccessPolicy{})
}

// AccessPolicy controls whether the API may accept remote HTTPS requests and
// which Host names are allowed. The default policy remains loopback-only.
type AccessPolicy struct {
	AllowRemote  bool
	AllowedHosts []string
}

// NewWithPolicy builds the API with an explicit request access policy.
func NewWithPolicy(authentication *auth.Manager, engine runtime.Engine, collector host.Collector, recorder *audit.Recorder, logger *slog.Logger, access AccessPolicy) http.Handler {
	access.AllowedHosts = append([]string(nil), access.AllowedHosts...)
	server := &Server{auth: authentication, runtime: engine, host: collector, audit: recorder, logger: logger, access: access}

	// A ServeMux picks the handler for each request. Since Go 1.22 patterns can
	// include the HTTP method and path parameters like {id}.
	mux := http.NewServeMux()

	// Login is the only API route that does not require an existing session.
	mux.HandleFunc("POST /api/v1/auth/login", server.login)

	// Every other API route is wrapped by protect(), which checks the session.
	// The small "secured" helper avoids repeating that wrapping on each line.
	secured := func(pattern string, handler http.HandlerFunc) {
		mux.Handle(pattern, server.protect(handler))
	}
	secured("GET /api/v1/auth/session", server.session)
	secured("GET /api/v1/auth/sessions", server.sessions)
	secured("POST /api/v1/auth/logout", server.logout)
	secured("DELETE /api/v1/auth/sessions/{id}", server.revokeSession)
	secured("GET /api/v1/host/vitals", server.vitals)
	secured("GET /api/v1/runtime", server.runtimeStatus)
	secured("GET /api/v1/containers", server.containers)
	secured("POST /api/v1/containers", server.create)
	secured("GET /api/v1/containers/{id}", server.inspect)
	secured("PUT /api/v1/containers/{id}", server.update)
	secured("POST /api/v1/containers/{id}/start", server.start)
	secured("POST /api/v1/containers/{id}/stop", server.stop)
	secured("POST /api/v1/containers/{id}/kill", server.kill)
	secured("POST /api/v1/containers/{id}/restart", server.restart)
	secured("DELETE /api/v1/containers/{id}", server.delete)
	secured("GET /api/v1/containers/{id}/logs", server.logs)
	secured("POST /api/v1/containers/{id}/exec", server.exec)
	secured("GET /api/v1/containers/{id}/terminal", server.execTerminal)
	secured("GET /api/v1/images", server.images)
	secured("POST /api/v1/images/pull", server.pullImage)
	secured("POST /api/v1/images/prune", server.pruneImages)
	secured("DELETE /api/v1/images", server.deleteImage)
	// Networks (virtual switches for containers); handlers are in networks.go.
	secured("GET /api/v1/networks", server.networks)
	secured("POST /api/v1/networks", server.createNetwork)
	secured("PUT /api/v1/networks/{name}", server.updateNetwork)
	secured("DELETE /api/v1/networks/{name}", server.deleteNetwork)
	secured("GET /api/v1/host/interfaces", server.hostInterfaces)
	// Storage volumes are independent of container lifecycles: removing a
	// container leaves its attached data intact until the volume is deleted.
	secured("GET /api/v1/volumes", server.volumes)
	secured("POST /api/v1/volumes", server.createVolume)
	secured("PUT /api/v1/volumes/{name}", server.resizeVolume)
	secured("DELETE /api/v1/volumes/{name}", server.deleteVolume)

	// The web console files (HTML/JS/CSS) are public: they contain no secrets.
	// All real data comes from the protected API routes above.
	// We serve only an explicit list of files and answer 404 for anything else.
	assets := http.FileServer(http.FS(ui.Files))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/app.js", "/components.js", "/forms.js", "/networks.js", "/containers.js", "/container-form.js", "/overview.js", "/tasks.js", "/api.js", "/storage.js", "/terminal.js", "/sessions.js", "/styles.css":
			assets.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	// localOnly wraps everything, so its checks run before any route.
	return server.localOnly(mux)
}

// vitals handles GET /api/v1/host/vitals and returns host Metrics.
func (s *Server) vitals(w http.ResponseWriter, r *http.Request) {
	metrics, err := s.host.Collect()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.respond(w, r, http.StatusOK, metrics)
}

// runtimeStatus handles GET /api/v1/runtime: is containerd reachable, and which version?
func (s *Server) runtimeStatus(w http.ResponseWriter, r *http.Request) {
	// "defer cancel()" frees the timer as soon as the handler returns.
	ctx, cancel := context.WithTimeout(r.Context(), runtimeStatusTimeout)
	defer cancel()
	version, err := s.runtime.Version(ctx)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, err.Error())
		return
	}
	s.respond(w, r, http.StatusOK, map[string]string{"version": version, "namespace": runtime.Namespace, "velod_version": buildversion.Version})
}
