// This file shares audited mutations, JSON handling and runtime error responses.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/containerd/errdefs"
)

// mutate is the shared, reusable wrapper for every operation that changes state.
// New actions (pause, restart, ...) only need to call mutate with their own
// operation function; auditing and error handling come for free.
// It answers "204 No Content" on success.
func (s *Server) mutate(w http.ResponseWriter, r *http.Request, action, target string, timeout time.Duration, operation func(context.Context) error) {
	s.mutateWithResult(w, r, action, target, timeout, func(ctx context.Context) (any, error) {
		return nil, operation(ctx)
	})
}

// mutateWithResult is mutate for operations that return something to show:
// a non-nil result is sent as JSON with "200 OK".
//
// It writes two audit records:
//   - "intent" BEFORE the change. If audit writing is broken, the change never
//     happens, so there are no unrecorded actions.
//   - "success"/"failure" AFTER the change. If this second write fails, we say
//     so explicitly, because the operation itself has already run.
func (s *Server) mutateWithResult(w http.ResponseWriter, r *http.Request, action, target string, timeout time.Duration, operation func(context.Context) (any, error)) {
	actor := currentSession(r).Username
	if err := s.audit.Write(actor, action, target, "intent"); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	result, err := operation(ctx)

	outcome := "success"
	if err != nil {
		outcome = "failure"
	}
	if auditErr := s.audit.Write(actor, action, target, outcome); auditErr != nil {
		s.fail(w, r, http.StatusInternalServerError, fmt.Sprintf("operation outcome %s, but audit recording failed: %v", outcome, auditErr))
		return
	}
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	if result == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.respond(w, r, http.StatusOK, result)
}

// runtimeFailure converts a runtime error into the most fitting HTTP status code.
// The runtime package marks errors with containerd's errdefs categories, and we
// map each category here. Anything unrecognised becomes 503 (service unavailable).
func (s *Server) runtimeFailure(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errdefs.IsNotFound(err):
		status = http.StatusNotFound // 404
	case errdefs.IsInvalidArgument(err):
		status = http.StatusBadRequest // 400
	case errdefs.IsPermissionDenied(err):
		status = http.StatusForbidden // 403
	case errdefs.IsAlreadyExists(err), errdefs.IsFailedPrecondition(err):
		status = http.StatusConflict // 409
	}
	s.fail(w, r, status, err.Error())
}

// decode reads a JSON request body into target, strictly:
//   - Content-Type must be application/json
//   - the body may be at most maxBodyBytes
//   - unknown fields are rejected (catches typos like "imgae")
//   - exactly one JSON value is allowed
//
// It writes the error response itself and returns false on failure, so callers
// can simply do: if !s.decode(...) { return }
func (s *Server) decode(w http.ResponseWriter, r *http.Request, target any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		s.fail(w, r, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		s.fail(w, r, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	// Try to read a second value: we expect "end of input" (io.EOF).
	if err := decoder.Decode(new(any)); err != io.EOF {
		s.fail(w, r, http.StatusBadRequest, "body must contain exactly one JSON object")
		return false
	}
	return true
}

// fail logs a failed request and sends a JSON error in one consistent shape:
//
//	{"error": {"message": "..."}}
//
// The web UI (ui/api.js) reads error.message from this shape.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, message string) {
	s.logger.Warn("request failed", "method", r.Method, "path", r.URL.Path, "status", status, "error", message)
	s.respond(w, r, status, map[string]any{"error": map[string]string{"message": message}})
}

// respond writes value as a JSON response with the given status code.
// Every successful or failed JSON response goes through here.
func (s *Server) respond(w http.ResponseWriter, r *http.Request, status int, value any) {
	// Convert to JSON first, before writing the status. Once a status is sent it
	// cannot be changed, so an encoding error would otherwise look like a
	// successful response with a broken body.
	data, err := json.Marshal(value)
	if err != nil {
		s.logger.Error("encode response", "path", r.URL.Path, "error", err)
		http.Error(w, "unable to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		// The client probably disconnected; nothing more we can do but log it.
		s.logger.Warn("write response", "path", r.URL.Path, "error", err)
	}
}
