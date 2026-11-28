// This file builds OCI configuration, storage mounts and generated network files.
package runtime

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// specOptions lists the changes VeloOS makes to the image's defaults to build
// a container's OCI "spec" (the description of how its process runs). Create
// and Update share it, so an edited container is built exactly like a new one.
//
// Order matters: later options override earlier ones (e.g. our env vars
// override the image's).
func (c *Containerd) specOptions(image client.Image, id string, args []string, env map[string]string, settings Settings, processLabel, mountLabel string) []oci.SpecOpts {
	options := []oci.SpecOpts{
		oci.WithImageConfig(image), // start from the image's own settings (command, user, env)
		oci.WithEnv(envList(env)),  // add or override environment variables
		oci.WithHostname(id),       // the container's hostname is its name
		oci.WithNoNewPrivileges,    // the process can never gain extra privileges (e.g. via setuid)
		oci.WithMemoryLimit(uint64(settings.MemoryMiB) * 1024 * 1024), // cap RAM usage
		oci.WithPidsLimit(int64(settings.PidsLimit)),                  // cap the number of processes (stops "fork bombs")
		seccomp.WithDefaultProfile(),                                  // block dangerous Linux system calls
		oci.WithMounts(c.containerMounts(id, settings.Mounts)),        // generated config plus user storage mappings
	}
	if processLabel != "" {
		options = append(options, oci.WithSelinuxLabel(processLabel), selinuxMountLabelSpec(mountLabel))
	}

	if settings.CPUs > 0 {
		quota := int64(math.Round(settings.CPUs * cpuPeriod))
		options = append(options, oci.WithCPUCFS(quota, cpuPeriod))
	}
	if len(args) > 0 {
		// Replace the image's default command with the one the user typed.
		options = append(options, oci.WithProcessArgs(args...))
	}
	return options
}

// containerMounts combines VeloOS-generated config files with the user's
// persistent storage mappings for the OCI runtime specification.
func (c *Containerd) containerMounts(id string, mounts []VolumeMount) []specs.Mount {
	result := c.generatedFileMounts(id)
	for _, mount := range mounts {
		source := mount.Source
		if mount.Type == "volume" {
			source = c.volumes.path(mount.Source)
		}
		options := []string{"rbind", "nosuid", "nodev"}
		if mount.ReadOnly {
			options = append(options, "ro")
		} else {
			options = append(options, "rw")
		}
		result = append(result, specs.Mount{
			Destination: mount.Target,
			Type:        "bind",
			Source:      source,
			Options:     options,
		})
	}
	return result
}

// containerStateDirectory holds the generated files for one container.
func (c *Containerd) containerStateDirectory(id string) string {
	return filepath.Join(c.stateDirectory, id)
}

// generatedFileMounts describes the read-only bind mounts that place our
// generated files over the image's /etc/resolv.conf and /etc/hosts.
func (c *Containerd) generatedFileMounts(id string) []specs.Mount {
	directory := c.containerStateDirectory(id)
	mount := func(name, target string) specs.Mount {
		return specs.Mount{
			Destination: target,
			Type:        "bind",
			Source:      filepath.Join(directory, name),
			Options:     []string{"rbind", "ro", "nosuid", "nodev", "noexec"},
		}
	}
	return []specs.Mount{mount("resolv.conf", "/etc/resolv.conf"), mount("hosts", "/etc/hosts")}
}

// writeGeneratedFile replaces a generated file's content IN PLACE. A bind mount
// points at the file itself, so writing a new file and renaming it would leave
// a running container looking at the old one.
func (c *Containerd) writeGeneratedFile(id, name, content string) error {
	directory := c.containerStateDirectory(id)
	// 0755/0644: the container's process may run as a non-root user and must
	// be able to read these files. They contain no secrets.
	if err := os.MkdirAll(directory, 0755); err != nil {
		return fmt.Errorf("prepare container files: %w", err)
	}
	if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0644); err != nil {
		return fmt.Errorf("write container %s: %w", name, err)
	}
	return nil
}
