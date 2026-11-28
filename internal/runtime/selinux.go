package runtime

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/selinux/go-selinux"
	"github.com/opencontainers/selinux/go-selinux/label"
)

const (
	SELinuxPrivate = "private"
	SELinuxShared  = "shared"

	selinuxProcessLabel = "io.veloos.selinux.process"
	selinuxMountLabel   = "io.veloos.selinux.mount"
)

func allocateSELinuxLabels() (string, string, error) {
	if !selinux.GetEnabled() {
		return "", "", nil
	}
	processLabel, mountLabel := selinux.ContainerLabels()
	if processLabel == "" || mountLabel == "" {
		selinux.ReleaseLabel(processLabel)
		return "", "", fmt.Errorf("SELinux is enabled but container labels are unavailable; install the distribution's container SELinux policy")
	}
	return processLabel, mountLabel, nil
}

func releaseSELinuxLabels(processLabel string) {
	selinux.ReleaseLabel(processLabel)
}

func (c *Containerd) storedSELinuxLabelsMatch(ctx context.Context, id, processLabel, mountLabel string) (bool, error) {
	container, err := c.client.LoadContainer(ctx, id)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check persisted SELinux labels: %w", err)
	}
	labels, err := container.Labels(ctx)
	if err != nil {
		return false, fmt.Errorf("read persisted SELinux labels: %w", err)
	}
	return labels[ownerLabel] == "true" &&
		labels[selinuxProcessLabel] == processLabel &&
		labels[selinuxMountLabel] == mountLabel, nil
}

func (c *Containerd) reserveStoredSELinuxLabels(ctx context.Context) error {
	if c.selinuxLabelsReserved {
		return nil
	}
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return fmt.Errorf("list containers for SELinux label reservation: %w", err)
	}
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil {
			return fmt.Errorf("read container %s SELinux labels: %w", container.ID(), err)
		}
		if labels[ownerLabel] == "true" && labels[selinuxProcessLabel] != "" {
			selinux.ReserveLabel(labels[selinuxProcessLabel])
		}
	}
	c.selinuxLabelsReserved = true
	return nil
}

func (c *Containerd) ensureSELinuxLabels(ctx context.Context, container client.Container, settings Settings) (string, string, error) {
	labels, err := container.Labels(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read container SELinux labels: %w", err)
	}
	processLabel, mountLabel := labels[selinuxProcessLabel], labels[selinuxMountLabel]
	if processLabel != "" && mountLabel != "" {
		return processLabel, mountLabel, nil
	}
	if processLabel != "" || mountLabel != "" {
		return "", "", fmt.Errorf("container %s has incomplete SELinux label metadata", container.ID())
	}

	processLabel, mountLabel, err = allocateSELinuxLabels()
	if err != nil || processLabel == "" {
		return processLabel, mountLabel, err
	}
	keepLabel := false
	defer func() {
		if !keepLabel {
			selinux.ReleaseLabel(processLabel)
		}
	}()

	image, err := container.Image(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read container image for SELinux labeling: %w", err)
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read container configuration for SELinux labeling: %w", err)
	}
	args, env, err := c.userCommand(ctx, container, spec)
	if err != nil {
		return "", "", fmt.Errorf("read container command for SELinux labeling: %w", err)
	}
	err = container.Update(ctx,
		client.UpdateContainerOpts(client.WithNewSpec(c.specOptions(image, container.ID(), args, env, settings, processLabel, mountLabel)...)),
		func(_ context.Context, _ *client.Client, record *containers.Container) error {
			if record.Labels == nil {
				record.Labels = make(map[string]string)
			}
			record.Labels[selinuxProcessLabel] = processLabel
			record.Labels[selinuxMountLabel] = mountLabel
			return nil
		},
	)
	if err != nil {
		persisted, verifyErr := c.storedSELinuxLabelsMatch(ctx, container.ID(), processLabel, mountLabel)
		if verifyErr != nil {
			keepLabel = true
			return "", "", fmt.Errorf("save SELinux container labels: %w; reservation retained because persistence could not be verified: %v", err, verifyErr)
		}
		keepLabel = persisted
		return "", "", fmt.Errorf("save SELinux container labels: %w", err)
	}
	keepLabel = true
	return processLabel, mountLabel, nil
}

func (c *Containerd) checkSELinuxMountClaims(ctx context.Context, id string, mounts []VolumeMount) error {
	if len(mounts) == 0 {
		return nil
	}
	wanted := make([]mountLabelClaim, 0, len(mounts))
	for _, mount := range mounts {
		wanted = append(wanted, mountLabelClaim{
			containerID: id,
			source:      c.mountSourcePath(mount),
			mode:        mount.SELinux,
		})
	}
	if err := validateMountLabelClaims(wanted, nil); err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}

	containers, err := c.client.Containers(ctx)
	if err != nil {
		return fmt.Errorf("list containers for SELinux mount validation: %w", err)
	}
	var existing []mountLabelClaim
	for _, container := range containers {
		if container.ID() == id {
			continue
		}
		labels, err := container.Labels(ctx)
		if err != nil {
			return fmt.Errorf("read container %s SELinux mounts: %w", container.ID(), err)
		}
		if labels[ownerLabel] != "true" {
			continue
		}
		settings, err := decodeSettings(labels)
		if err != nil {
			return fmt.Errorf("container %s: %w", container.ID(), err)
		}
		for _, mount := range settings.Mounts {
			existing = append(existing, mountLabelClaim{
				containerID: container.ID(),
				source:      c.mountSourcePath(mount),
				mode:        mount.SELinux,
			})
		}
	}
	if err := validateMountLabelClaims(wanted, existing); err != nil {
		return err
	}
	return nil
}

type mountLabelClaim struct {
	containerID string
	source      string
	mode        string
}

func validateMountLabelClaims(wanted, existing []mountLabelClaim) error {
	for index, claim := range wanted {
		for _, earlier := range wanted[:index] {
			if !pathsOverlap(earlier.source, claim.source) || earlier.mode == claim.mode {
				continue
			}
			return fmt.Errorf("overlapping sources %s and %s use different SELinux modes", earlier.source, claim.source)
		}
		for _, current := range existing {
			if claim.containerID == current.containerID || !pathsOverlap(claim.source, current.source) {
				continue
			}
			// A shared claim may migrate legacy mounts one container at a time;
			// the legacy container still needs an explicit mode before its next enforcing start.
			if claim.mode == "" && current.mode == "" ||
				claim.mode == SELinuxShared && (current.mode == "" || current.mode == SELinuxShared) {
				continue
			}
			return fmt.Errorf("%w: SELinux mount source %s overlaps container %s source %s with modes %q and %q; private labels cannot be shared",
				errdefs.ErrAlreadyExists, claim.source, current.containerID, current.source, claim.mode, current.mode)
		}
	}
	return nil
}

func (c *Containerd) mountSourcePath(mount VolumeMount) string {
	if mount.Type == "volume" {
		return filepath.Clean(c.volumes.path(mount.Source))
	}
	return filepath.Clean(mount.Source)
}

func validateEnforcingMountPolicies(mounts []VolumeMount, enforcing bool) error {
	if !enforcing {
		return nil
	}
	for index, mount := range mounts {
		if mount.SELinux == "" {
			return fmt.Errorf("%w: storage mapping %d (%s) needs selinux: %q or %q on an enforcing SELinux host; the existing source was not relabeled",
				errdefs.ErrFailedPrecondition, index+1, mount.Source, SELinuxPrivate, SELinuxShared)
		}
	}
	return nil
}

func (c *Containerd) relabelContainerStorage(id string, mounts []VolumeMount, mountLabel string) error {
	if mountLabel == "" || !selinux.GetEnabled() {
		return nil
	}
	if err := label.Relabel(c.containerStateDirectory(id), mountLabel, false); err != nil {
		return fmt.Errorf("relabel generated container files; their labels may be partially changed: %w", err)
	}
	for index, mount := range mounts {
		if mount.SELinux == "" {
			continue
		}
		source, err := c.volumes.mountedSource(mount)
		if err != nil {
			return fmt.Errorf("prepare SELinux storage mapping %d: %w", index+1, err)
		}
		if err := label.Relabel(source, mountLabel, mount.SELinux == SELinuxShared); err != nil {
			return fmt.Errorf("relabel storage source %s; its labels may be partially changed: %w", source, err)
		}
	}
	return nil
}

func selinuxMountLabelSpec(mountLabel string) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		if mountLabel == "" {
			return nil
		}
		if spec.Linux == nil {
			spec.Linux = &specs.Linux{}
		}
		spec.Linux.MountLabel = mountLabel
		return nil
	}
}
