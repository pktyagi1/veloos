// This file contains the HTTP handlers for managed storage volumes. The
// runtime owns filesystem creation and attachment checks; this layer only
// validates request shapes and applies the usual audit/error handling.
package api

import (
	"context"
	"net/http"

	"github.com/pktyagi1/veloos/internal/runtime"
)

// volumes returns managed-volume size and usage information.
func (s *Server) volumes(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	items, err := s.runtime.ListVolumes(ctx)
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]any{"volumes": items})
}

// createVolume provisions a new, hard-limited ext4 filesystem.
func (s *Server) createVolume(w http.ResponseWriter, r *http.Request) {
	var input runtime.VolumeSpec
	if !s.decode(w, r, &input) {
		return
	}
	if err := runtime.ValidateVolume(input); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.mutate(w, r, "volume.create", input.Name, lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.CreateVolume(ctx, input)
	})
}

// resizeVolume only allows safe growth. The runtime refuses changes while a
// container still references the volume, including stopped containers.
func (s *Server) resizeVolume(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SizeMiB int `json:"size_mib"`
	}
	if !s.decode(w, r, &input) {
		return
	}
	name := r.PathValue("name")
	s.mutate(w, r, "volume.resize", name, lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.ResizeVolume(ctx, name, input.SizeMiB)
	})
}

// deleteVolume removes an unused managed volume and its filesystem image.
func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mutate(w, r, "volume.delete", name, lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.DeleteVolume(ctx, name)
	})
}
