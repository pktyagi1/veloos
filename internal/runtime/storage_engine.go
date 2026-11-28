// This file integrates managed volumes with the engine and container attachments.
package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/containerd/errdefs"
)

// ListVolumes returns managed volumes and the containers that reference them.
func (c *Containerd) ListVolumes(ctx context.Context) ([]VolumeInfo, error) {
	volumes, err := c.volumes.list()
	if err != nil {
		return nil, err
	}
	attachments, err := c.volumeAttachments(ctx)
	if err != nil {
		return nil, err
	}
	for index := range volumes {
		volumes[index].AttachedTo = attachments[volumes[index].Name]
		if volumes[index].AttachedTo == nil {
			volumes[index].AttachedTo = []string{}
		}
	}
	return volumes, nil
}

// VolumeRecoveryProblems lists volumes that velod could not recover when it
// started. Those volumes are recovery-required; everything else is served.
func (c *Containerd) VolumeRecoveryProblems() []error {
	return c.volumes.recoveryProblems
}

// CreateVolume creates and mounts a size-limited ext4 filesystem.
func (c *Containerd) CreateVolume(ctx context.Context, spec VolumeSpec) error {
	if err := validateVolumeSpec(spec); err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()
	return c.volumes.create(ctx, spec)
}

// ResizeVolume grows an unused volume. Shrinking can discard user filesystems,
// so it is intentionally unsupported.
func (c *Containerd) ResizeVolume(ctx context.Context, name string, sizeMiB int) error {
	c.mutation.Lock()
	defer c.mutation.Unlock()
	attachments, err := c.volumeAttachments(ctx)
	if err != nil {
		return err
	}
	if containers := attachments[name]; len(containers) > 0 {
		return fmt.Errorf("%w: detach volume %s from %s before resizing it", errdefs.ErrFailedPrecondition, name, strings.Join(containers, ", "))
	}
	return c.volumes.resize(ctx, name, sizeMiB)
}

// DeleteVolume only deletes an unused volume, and only after its filesystem
// has been successfully unmounted.
func (c *Containerd) DeleteVolume(ctx context.Context, name string) error {
	c.mutation.Lock()
	defer c.mutation.Unlock()
	attachments, err := c.volumeAttachments(ctx)
	if err != nil {
		return err
	}
	if containers := attachments[name]; len(containers) > 0 {
		return fmt.Errorf("%w: detach volume %s from %s before deleting it", errdefs.ErrFailedPrecondition, name, strings.Join(containers, ", "))
	}
	return c.volumes.delete(ctx, name)
}

func (c *Containerd) volumeAttachments(ctx context.Context) (map[string][]string, error) {
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	attachments := make(map[string][]string)
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil {
			return nil, fmt.Errorf("read container %s settings: %w", container.ID(), err)
		}
		if labels[ownerLabel] != "true" {
			continue
		}
		settings, err := decodeSettings(labels)
		if err != nil {
			return nil, fmt.Errorf("container %s: %w", container.ID(), err)
		}
		for _, mount := range settings.Mounts {
			if mount.Type == "volume" {
				attachments[mount.Source] = append(attachments[mount.Source], container.ID())
			}
		}
	}
	for name := range attachments {
		sort.Strings(attachments[name])
	}
	return attachments, nil
}

// validateStorageMounts verifies volume references and resolves host folders
// before the settings are persisted in the containerd record.
func (c *Containerd) validateStorageMounts(mounts []VolumeMount) ([]VolumeMount, error) {
	resolved, err := resolveMountSources(mounts)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	for _, mount := range resolved {
		if mount.Type != "volume" {
			continue
		}
		if _, err := c.volumes.mountedSource(mount); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// validateStoredStorageMounts refuses to start if a previously resolved host
// folder now leads somewhere else, instead of silently mounting a new path.
func (c *Containerd) validateStoredStorageMounts(mounts []VolumeMount) error {
	resolved, err := c.validateStorageMounts(mounts)
	if err != nil {
		return err
	}
	for index, mount := range mounts {
		if mount.Type == "host_path" && resolved[index].Source != mount.Source {
			return fmt.Errorf("%w: host folder %s now resolves to %s; update the storage mapping before starting",
				errdefs.ErrFailedPrecondition, mount.Source, resolved[index].Source)
		}
	}
	return nil
}
