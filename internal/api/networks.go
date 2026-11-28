// This file holds the HTTP handlers for networks (virtual switches for
// containers). They follow the same pattern as the container
// handlers in containers.go: validate early, then run the change through mutate,
// which writes the audit records and maps errors to HTTP status codes.
package api

import (
	"context"
	"net/http"

	"github.com/pktyagi1/veloos/internal/runtime"
)

// networks handles GET /api/v1/networks.
func (s *Server) networks(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	items, err := s.runtime.ListNetworks(ctx)
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]any{"networks": items})
}

// hostInterfaces handles GET /api/v1/host/interfaces: the NICs a LAN network
// can use as its parent.
func (s *Server) hostInterfaces(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	items, err := s.runtime.HostInterfaces(ctx)
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]any{"interfaces": items})
}

// createNetwork handles POST /api/v1/networks with a runtime.NetworkSpec body.
func (s *Server) createNetwork(w http.ResponseWriter, r *http.Request) {
	var input runtime.NetworkSpec
	if !s.decode(w, r, &input) {
		return
	}
	if err := runtime.ValidateNetwork(input); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.mutate(w, r, "network.create", input.Name, lifecycleTimeout, func(ctx context.Context) error {
		_, err := s.runtime.CreateNetwork(ctx, input)
		return err
	})
}

// updateNetwork handles PUT /api/v1/networks/{name}. The body is the complete
// new definition; the name in the body may be left out.
func (s *Server) updateNetwork(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var input runtime.NetworkSpec
	if !s.decode(w, r, &input) {
		return
	}
	if input.Name == "" {
		input.Name = name
	}
	if err := runtime.ValidateNetwork(input); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.mutate(w, r, "network.update", name, lifecycleTimeout, func(ctx context.Context) error {
		_, err := s.runtime.UpdateNetwork(ctx, name, input)
		return err
	})
}

// deleteNetwork handles DELETE /api/v1/networks/{name}.
func (s *Server) deleteNetwork(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mutate(w, r, "network.delete", name, lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.DeleteNetwork(ctx, name)
	})
}
