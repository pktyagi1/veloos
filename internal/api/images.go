// This file handles image inventory, pulls, deletion and pruning.
package api

import (
	"context"
	"net/http"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func (s *Server) images(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	items, err := s.runtime.ListImages(ctx)
	if err != nil {
		s.runtimeFailure(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, map[string]any{"images": items})
}

func (s *Server) pullImage(w http.ResponseWriter, r *http.Request) {
	var input runtime.ImageRequest
	if !s.decode(w, r, &input) {
		return
	}
	s.mutateWithResult(w, r, "image.pull", input.Reference, imagePullTimeout, func(ctx context.Context) (any, error) {
		return s.runtime.PullImage(ctx, input.Reference)
	})
}

func (s *Server) deleteImage(w http.ResponseWriter, r *http.Request) {
	var input runtime.ImageRequest
	if !s.decode(w, r, &input) {
		return
	}
	s.mutate(w, r, "image.delete", input.Reference, lifecycleTimeout, func(ctx context.Context) error {
		return s.runtime.RemoveImage(ctx, input.Reference)
	})
}

func (s *Server) pruneImages(w http.ResponseWriter, r *http.Request) {
	s.mutateWithResult(w, r, "image.prune", "unused managed images", imagePullTimeout, func(ctx context.Context) (any, error) {
		return s.runtime.PruneImages(ctx)
	})
}
