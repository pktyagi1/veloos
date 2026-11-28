// This file implements image inventory, pull, delete and prune commands.
package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func (c *command) image(ctx context.Context, args []string) error {
	action, rest := resourceAction(args)
	if action == "help" {
		_, err := fmt.Fprintln(c.out, `Usage: veloctl image list|pull|delete|prune
  list                         List images visible in VeloOS's containerd namespace
  pull REFERENCE               Pull and unpack an image
  delete REFERENCE             Remove a VeloOS-managed, unused image (alias: rmi)
  prune --force                Remove all unused VeloOS-managed images
Foreign images are listed but cannot be removed by VeloOS.`)
		return err
	}
	fs := c.flags("image "+action, "image "+action+" [REFERENCE]")
	force := false
	if action == "prune" {
		fs.BoolVar(&force, "force", false, "confirm removal of all unused VeloOS-managed images")
		fs.BoolVar(&force, "f", false, "confirm removal (alias for --force)")
	}
	if err := parseFlags(fs, rest); err != nil {
		return err
	}
	switch action {
	case "prune":
		if fs.NArg() != 0 {
			return errors.New("image prune takes no arguments")
		}
		if !force {
			return errors.New("image prune removes all unused VeloOS-managed images; pass --force to confirm")
		}
		var result runtime.ImagePruneResult
		if _, err := c.client.request(ctx, "POST", "/api/v1/images/prune", nil, &result); err != nil {
			return err
		}
		if c.output == "json" {
			return c.writeJSON(result)
		}
		for _, name := range result.Deleted {
			if _, err := fmt.Fprintf(c.out, "removed: %s\n", name); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(c.out, "Removed %d image record(s). Actual disk space reclaimed may differ.\n", len(result.Deleted))
		return err
	case "list":
		if fs.NArg() != 0 {
			return errors.New("image list takes no arguments")
		}
		return c.read(ctx, "/api/v1/images", "images")
	case "pull", "delete":
		if fs.NArg() != 1 || fs.Arg(0) == "" {
			return errors.New("exactly one image reference is required")
		}
		reference := fs.Arg(0)
		if err := runtime.ValidateImageReference(reference); err != nil {
			return err
		}
		if action == "pull" {
			var result runtime.ImageInfo
			if _, err := c.client.request(ctx, "POST", "/api/v1/images/pull",
				runtime.ImageRequest{Reference: reference}, &result); err != nil {
				return err
			}
			if c.output == "json" {
				return c.writeJSON(result)
			}
			_, err := fmt.Fprintf(c.out, "image pull: %s (%d bytes, %s)\n", result.Name, result.SizeBytes, result.Digest)
			return err
		}
		if _, err := c.client.request(ctx, "DELETE", "/api/v1/images",
			runtime.ImageRequest{Reference: reference}, nil); err != nil {
			return err
		}
		return c.success("image", "delete", reference)
	default:
		return fmt.Errorf("unknown image action %q", action)
	}
}
