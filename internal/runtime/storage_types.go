// This file defines storage contracts and validates volumes and mount definitions.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	minVolumeMiB = 32
	maxVolumeMiB = 1024 * 1024
	maxMounts    = 16
)

// VolumeSpec is the persistent definition of one VeloOS-managed volume.
// Increasing SizeMiB is supported; shrinking is refused to protect data.
type VolumeSpec struct {
	Name    string `json:"name"`
	SizeMiB int    `json:"size_mib"`
}

// VolumeInfo is a volume's configuration and measured filesystem usage. Usage
// is nil while the filesystem is offline, so the API reports null, not zero.
type VolumeInfo struct {
	VolumeSpec
	Status         string   `json:"status"` // ready, recovery-required, or deletion-pending
	UsedBytes      *uint64  `json:"used_bytes"`
	AvailableBytes *uint64  `json:"available_bytes"`
	AttachedTo     []string `json:"attached_to"`
}

// VolumeMount connects either a managed volume or an existing host directory
// to an absolute path inside a container.
type VolumeMount struct {
	Type     string `json:"type"` // "volume" or "host_path"
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	SELinux  string `json:"selinux,omitempty"` // empty, SELinuxPrivate, or SELinuxShared
}

// UnmarshalJSON makes host-folder mounts safe by default while still allowing
// API clients to explicitly request a writable mapping.
func (mount *VolumeMount) UnmarshalJSON(data []byte) error {
	var input struct {
		Type     string `json:"type"`
		Source   string `json:"source"`
		Target   string `json:"target"`
		ReadOnly *bool  `json:"read_only"`
		SELinux  string `json:"selinux"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return err
	}
	mount.Type = input.Type
	mount.Source = input.Source
	mount.Target = input.Target
	mount.SELinux = input.SELinux
	mount.ReadOnly = input.Type == "host_path"
	if input.ReadOnly != nil {
		mount.ReadOnly = *input.ReadOnly
	}
	return nil
}

// StorageManager is embedded in Engine so the API can manage storage without
// depending on the concrete containerd implementation.
type StorageManager interface {
	ListVolumes(context.Context) ([]VolumeInfo, error)
	CreateVolume(context.Context, VolumeSpec) error
	ResizeVolume(context.Context, string, int) error
	DeleteVolume(context.Context, string) error
}

// validateVolumeSpec keeps names safe for paths and applies clear size bounds.
func validateVolumeSpec(spec VolumeSpec) error {
	if !idPattern.MatchString(spec.Name) {
		return fmt.Errorf("volume name must start with a lowercase letter and contain only lowercase letters, digits and hyphens")
	}
	if spec.SizeMiB < minVolumeMiB || spec.SizeMiB > maxVolumeMiB {
		return fmt.Errorf("volume size must be between %d MiB and %d MiB", minVolumeMiB, maxVolumeMiB)
	}
	return nil
}

// ValidateVolume checks an API volume request without changing the host.
func ValidateVolume(spec VolumeSpec) error {
	return validateVolumeSpec(spec)
}

// validateMountDefinitions checks names and container-side paths without
// touching the filesystem, so it can also be used by request unit tests.
func validateMountDefinitions(mounts []VolumeMount) error {
	if len(mounts) > maxMounts {
		return fmt.Errorf("a container may have at most %d storage mappings", maxMounts)
	}
	for index, mount := range mounts {
		if mount.SELinux != "" && mount.SELinux != SELinuxPrivate && mount.SELinux != SELinuxShared {
			return fmt.Errorf("mapping %d: selinux must be %q or %q when set", index+1, SELinuxPrivate, SELinuxShared)
		}
		switch mount.Type {
		case "volume":
			if !idPattern.MatchString(mount.Source) {
				return fmt.Errorf("mapping %d: invalid managed volume name", index+1)
			}
		case "host_path":
			if !filepath.IsAbs(mount.Source) || filepath.Clean(mount.Source) != mount.Source {
				return fmt.Errorf("mapping %d: host folder must be a clean absolute path", index+1)
			}
		default:
			return fmt.Errorf("mapping %d: type must be \"volume\" or \"host_path\"", index+1)
		}
		if !filepath.IsAbs(mount.Target) || filepath.Clean(mount.Target) != mount.Target || mount.Target == "/" {
			return fmt.Errorf("mapping %d: container path must be a clean absolute path other than /", index+1)
		}
		for _, generated := range []string{"/etc/hosts", "/etc/resolv.conf"} {
			if pathsOverlap(mount.Target, generated) {
				return fmt.Errorf("mapping %d: container path overlaps VeloOS-managed file %s", index+1, generated)
			}
		}
		for earlier := 0; earlier < index; earlier++ {
			if pathsOverlap(mounts[earlier].Target, mount.Target) {
				return fmt.Errorf("container paths %s and %s overlap", mounts[earlier].Target, mount.Target)
			}
		}
	}
	return nil
}

// isProtectedHostPath rejects system pseudo-filesystems and the root itself.
// Administrators may still choose application data elsewhere on the host.
func isProtectedHostPath(path string) bool {
	for _, protected := range []string{"/", "/proc", "/sys", "/dev", "/run"} {
		if path == protected || strings.HasPrefix(path, protected+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+string(os.PathSeparator)) ||
		strings.HasPrefix(b, a+string(os.PathSeparator))
}
