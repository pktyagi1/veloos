// This file implements managed-volume inventory and lifecycle commands.
package cli

import (
	"context"
	"fmt"
	"net/url"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func (c *command) volume(ctx context.Context, args []string) error {
	action, rest := resourceAction(args)
	if action == "help" {
		_, err := fmt.Fprintln(c.out, `Usage: veloctl volume list|inspect|create|resize|delete
  create NAME --size-mib N    Reserve and format a managed ext4 volume
  resize NAME --size-mib N    Grow an unattached volume (never shrink)
  inspect NAME               Show status, capacity, usage and attachments
  delete NAME                Permanently erase an unattached volume
Stopped containers still count as references. Deletion is explicit and
noninteractive; it can also retry a deletion-pending volume.`)
		return err
	}
	fs := c.flags("volume "+action, "volume "+action+" [NAME] [flags]")
	if action == "create" || action == "resize" {
		size := fs.Int("size-mib", 0, "required capacity in MiB (32 through 1048576)")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		name, err := nameArgument(fs)
		if err != nil {
			return err
		}
		input := runtime.VolumeSpec{Name: name, SizeMiB: *size}
		if err := runtime.ValidateVolume(input); err != nil {
			return err
		}
		if action == "resize" {
			return c.mutate(ctx, "PUT", "/api/v1/volumes/"+url.PathEscape(name),
				map[string]int{"size_mib": *size}, "volume", action, name)
		}
		return c.mutate(ctx, "POST", "/api/v1/volumes", input, "volume", action, name)
	}
	return c.inventoryAction(ctx, "volume", "volumes", action, fs, rest)
}
