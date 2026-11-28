// This file translates container HTTP requests into runtime operations.
package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/pktyagi1/veloos/internal/runtime"
)

// containers handles GET /api/v1/containers and returns the container list.
func (s *Server) containers(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	items, err := s.runtime.List(ctx)
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]any{"containers": items})
}

// create handles POST /api/v1/containers with a runtime.CreateRequest body.
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var input runtime.CreateRequest
	if !s.decode(w, r, &input) {
		return
	}
	// Validate before auditing or pulling, so obvious mistakes fail fast.
	if err := runtime.ValidateCreate(input); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.mutate(w, r, "container.create", input.ID, createTimeout, func(ctx context.Context) error {
		return s.runtime.Create(ctx, input)
	})
}

// start, stop, kill, restart and delete all follow the same pattern: read {id}
// from the URL and run the matching Engine method through mutate (which
// handles auditing).

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	s.mutate(w, r, "container.start", r.PathValue("id"), lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.Start(ctx, r.PathValue("id"))
	})
}

// stop is the graceful "Shut down": SIGTERM, then SIGKILL after a grace period.
func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	s.mutate(w, r, "container.stop", r.PathValue("id"), lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.Stop(ctx, r.PathValue("id"), runtime.StopOptions{})
	})
}

// kill is the forced "Power off": SIGKILL at once. During a slow graceful
// stop it speeds that stop up.
func (s *Server) kill(w http.ResponseWriter, r *http.Request) {
	s.mutate(w, r, "container.kill", r.PathValue("id"), lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.Stop(ctx, r.PathValue("id"), runtime.StopOptions{Force: true})
	})
}

func (s *Server) restart(w http.ResponseWriter, r *http.Request) {
	s.mutate(w, r, "container.restart", r.PathValue("id"), lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.Restart(ctx, r.PathValue("id"))
	})
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	s.mutate(w, r, "container.delete", r.PathValue("id"), lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.Delete(ctx, r.PathValue("id"))
	})
}

// inspect handles GET /api/v1/containers/{id}: all details of one container.
func (s *Server) inspect(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	details, err := s.runtime.Inspect(ctx, r.PathValue("id"))
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, details)
}

// update handles PUT /api/v1/containers/{id} with a runtime.UpdateRequest
// body (the "Edit settings" dialog) and answers with a runtime.UpdateResult.
func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	var input runtime.UpdateRequest
	if !s.decode(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	s.mutateWithResult(w, r, "container.update", id, lifecycleTimeout, func(ctx context.Context) (any, error) {
		return s.runtime.Update(ctx, id, input)
	})
}

// logs handles GET /api/v1/containers/{id}/logs and returns recent output.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	if rawOffset, exists := r.URL.Query()["offset"]; exists {
		if len(rawOffset) != 1 {
			s.fail(w, r, http.StatusBadRequest, "offset must be supplied once")
			return
		}
		offset, err := strconv.ParseInt(rawOffset[0], 10, 64)
		if err != nil || offset < -1 {
			s.fail(w, r, http.StatusBadRequest, "offset must be -1 or a nonnegative byte offset")
			return
		}
		generations := r.URL.Query()["generation"]
		if len(generations) > 1 || len(r.URL.Query().Get("generation")) > 128 {
			s.fail(w, r, http.StatusBadRequest, "generation must be supplied at most once and be at most 128 bytes")
			return
		}
		chunk, err := s.runtime.LogsFrom(ctx, r.PathValue("id"), offset, r.URL.Query().Get("generation"))
		if err != nil {
			s.runtimeFailure(w, r, err)
			return
		}
		s.respond(w, r, http.StatusOK, chunk)
		return
	}
	logs, err := s.runtime.Logs(ctx, r.PathValue("id"))
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]string{"logs": logs})
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	var input runtime.ExecRequest
	if !s.decode(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	s.mutateWithResult(w, r, "container.exec", id, execTimeout, func(ctx context.Context) (any, error) {
		return s.runtime.Exec(ctx, id, input.Args)
	})
}
