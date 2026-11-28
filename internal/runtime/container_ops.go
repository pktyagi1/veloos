// This file adds the "day 2" container operations behind the console's
// container page: Restart, Inspect (all details of one container) and Update
// (the "Edit settings" dialog).
//
// Which changes need a restart? It depends on when Linux reads the setting:
//   - Restart policy: only VeloOS reads it            -> applied at once
//   - Memory, CPU and process limits: cgroup values   -> changed on the running
//     container immediately ("hot" change, like VM hot-add)
//   - Command, environment, network, static IP, ports and storage mappings:
//     saved in the process/task configuration        -> need a restart
//
// A running container is only restarted when the request allows it
// (RestartIfNeeded). Otherwise the change is refused with a clear message, so
// nothing is ever restarted by surprise.
package runtime

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// ContainerDetails is everything the console's container page shows: the
// summary from List plus the configuration that List leaves out.
type ContainerDetails struct {
	Container
	// Args and Env are what the user chose, which is exactly what the
	// "Edit settings" form needs. Args is empty when the image's default
	// command is used; Env lists only variables added on top of the image's.
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
	// Command is the full command line that actually runs.
	Command   []string  `json:"command"`
	Hostname  string    `json:"hostname"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Runtime   string    `json:"runtime"`     // e.g. io.containerd.runc.v2
	LogPath   string    `json:"log_path"`    // where the output is stored on the host
	Snapshot  string    `json:"snapshotter"` // filesystem driver, e.g. overlayfs
}

// UpdateRequest is the complete new configuration of a container, as sent by
// the "Edit settings" dialog. Every field is replaced (not merged), so the
// form always sends all values. The name and image cannot change.
type UpdateRequest struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
	Settings
	// RestartIfNeeded allows restarting a running container when a change
	// needs it ("Save and restart" in the console).
	RestartIfNeeded bool `json:"restart_if_needed"`
}

// UpdateResult tells the console what happened, so it can say so.
type UpdateResult struct {
	Changed     []string `json:"changed"`      // e.g. ["memory limit", "network"]; empty if nothing changed
	AppliedLive bool     `json:"applied_live"` // limits were changed on the running container
	Restarted   bool     `json:"restarted"`    // the container was restarted to apply the changes
}

// Restart stops a container (gracefully) and starts it again, as one
// operation. A container that is not running is simply started.
func (c *Containerd) Restart(ctx context.Context, id string) error {
	done, err := c.beginOperation(id, OperationRestarting)
	if err != nil {
		return err
	}
	defer done()
	c.mutation.Lock()
	defer c.mutation.Unlock()

	container, labels, err := c.managedContainer(ctx, id)
	if err != nil {
		return err
	}
	settings, err := decodeSettings(labels)
	if err != nil {
		return err
	}
	// Stop if there is a task, or the supervisor is about to restart one.
	_, err = container.Task(ctx, nil)
	if err == nil || labels[desiredLabel] == desiredRunning {
		if err := c.stopLocked(ctx, container, labels, settings, StopOptions{}); err != nil {
			return err
		}
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("read task: %w", err)
	}
	return c.startLocked(ctx, container, settings)
}

// Inspect returns all details of one container. It only reads, so like List
// it does not take the mutation lock.
func (c *Containerd) Inspect(ctx context.Context, id string) (ContainerDetails, error) {
	container, labels, err := c.managedContainer(ctx, id)
	if err != nil {
		return ContainerDetails{}, err
	}
	info, err := container.Info(ctx)
	if err != nil {
		return ContainerDetails{}, fmt.Errorf("read container: %w", err)
	}
	summary, err := c.summarize(ctx, container, info.Image, labels)
	if err != nil {
		return ContainerDetails{}, err
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return ContainerDetails{}, fmt.Errorf("read container configuration: %w", err)
	}
	args, env, err := c.userCommand(ctx, container, spec)
	if err != nil {
		return ContainerDetails{}, err
	}
	details := ContainerDetails{
		Container: summary, Args: args, Env: env,
		Hostname: spec.Hostname, CreatedAt: info.CreatedAt, UpdatedAt: info.UpdatedAt,
		Runtime: info.Runtime.Name, LogPath: c.logPath(id), Snapshot: info.Snapshotter,
	}
	if spec.Process != nil {
		details.Command = spec.Process.Args
	}
	return details, nil
}

// defaultPathEnv is the PATH containerd adds when an image does not set one
// (defaultUnixEnv in containerd's pkg/oci).
const defaultPathEnv = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// userCommand works out which command and environment variables the user
// chose, by comparing the container's spec with the image's own defaults.
// Anything that differs was set by the user.
//
// The defaults come straight from the image configuration (the same values
// oci.WithImageConfig copies into a new spec). Building a whole baseline spec
// instead would mount the container's filesystem a second time, which
// overlayfs does not allow while the container runs.
func (c *Containerd) userCommand(ctx context.Context, container client.Container, spec *oci.Spec) ([]string, map[string]string, error) {
	image, err := container.Image(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read container image: %w", err)
	}
	imageSpec, err := image.Spec(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read image defaults: %w", err)
	}
	if spec.Process == nil {
		return []string{}, map[string]string{}, nil
	}
	args, env := userChoices(spec.Process.Args, spec.Process.Env, imageSpec.Config)
	return args, env, nil
}

// userChoices compares a container's command and environment with its
// image's defaults. It returns the command only if the user replaced it
// (empty = image default) and only the variables the user added or changed.
func userChoices(processArgs, processEnv []string, config ocispec.ImageConfig) ([]string, map[string]string) {
	args := []string{}
	if !slices.Equal(processArgs, append(slices.Clone(config.Entrypoint), config.Cmd...)) {
		args = slices.Clone(processArgs)
	}
	baseline := config.Env
	if !slices.ContainsFunc(config.Env, func(entry string) bool { return strings.HasPrefix(entry, "PATH=") }) {
		baseline = append(slices.Clone(config.Env), defaultPathEnv)
	}
	env := map[string]string{}
	for _, entry := range processEnv {
		if slices.Contains(baseline, entry) {
			continue // an image default, not the user's choice
		}
		key, value, _ := strings.Cut(entry, "=")
		env[key] = value
	}
	return args, env
}

// Update replaces a container's configuration (see the top of this file for
// which changes are applied live and which need a restart).
func (c *Containerd) Update(ctx context.Context, id string, request UpdateRequest) (UpdateResult, error) {
	var result UpdateResult
	done, err := c.beginOperation(id, OperationReconfiguring)
	if err != nil {
		return result, err
	}
	defer done()
	c.mutation.Lock()
	defer c.mutation.Unlock()

	container, labels, err := c.managedContainer(ctx, id)
	if err != nil {
		return result, err
	}
	info, err := container.Info(ctx)
	if err != nil {
		return result, fmt.Errorf("read container: %w", err)
	}
	// The same rules as for a new container. The name and image stay.
	wanted := CreateRequest{ID: id, Image: info.Image, Args: request.Args, Env: request.Env, Settings: request.Settings}
	if err := ValidateCreate(wanted); err != nil {
		return result, fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	wanted = wanted.withDefaults()
	wanted.Mounts, err = c.validateStorageMounts(wanted.Mounts)
	if err != nil {
		return result, err
	}
	settings := wanted.Settings
	old, err := decodeSettings(labels)
	if err != nil {
		return result, err
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return result, fmt.Errorf("read container configuration: %w", err)
	}
	oldArgs, oldEnv, err := c.userCommand(ctx, container, spec)
	if err != nil {
		return result, err
	}

	// Work out what changes, and whether that needs a restart.
	result.Changed = describeChanges(oldArgs, oldEnv, old, wanted.Args, wanted.Env, settings)
	if len(result.Changed) == 0 {
		return result, nil
	}
	if err := c.checkSELinuxMountClaims(ctx, id, settings.Mounts); err != nil {
		return result, err
	}
	networkChanged := old.Network != settings.Network || !sameIPOrEmpty(old.StaticIP, settings.StaticIP) || !slices.Equal(old.Ports, settings.Ports)
	mountsChanged := !slices.Equal(old.Mounts, settings.Mounts)
	needsRestart := networkChanged || mountsChanged || !slices.Equal(oldArgs, wanted.Args) || !maps.Equal(oldEnv, wanted.Env)
	limitsChanged := old.MemoryMiB != settings.MemoryMiB || old.CPUs != settings.CPUs || old.PidsLimit != settings.PidsLimit

	if networkChanged {
		if err := c.checkNetworkChoice(settings); err != nil {
			return result, err
		}
		if err := c.checkClaims(ctx, id, settings); err != nil {
			return result, err
		}
	}
	task, running, err := runningTask(ctx, container)
	if err != nil {
		return result, err
	}
	if running && needsRestart && !request.RestartIfNeeded {
		return result, fmt.Errorf("%w: changing the command, environment, network or storage mappings of a running container needs a restart; stop it first or choose \"Save and restart\"", errdefs.ErrFailedPrecondition)
	}
	image, err := container.Image(ctx)
	if err != nil {
		return result, fmt.Errorf("read container image: %w", err)
	}
	settingsText, err := encodeSettings(settings)
	if err != nil {
		return result, fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	processLabel, mountLabel := labels[selinuxProcessLabel], labels[selinuxMountLabel]
	allocatedSELinuxLabel := false
	if processLabel == "" && mountLabel == "" {
		if err := c.reserveStoredSELinuxLabels(ctx); err != nil {
			return result, err
		}
		processLabel, mountLabel, err = allocateSELinuxLabels()
		if err != nil {
			return result, err
		}
		allocatedSELinuxLabel = processLabel != ""
	} else if processLabel == "" || mountLabel == "" {
		return result, fmt.Errorf("container %s has incomplete SELinux label metadata", id)
	}
	keepSELinuxLabel := false
	defer func() {
		if allocatedSELinuxLabel && !keepSELinuxLabel {
			releaseSELinuxLabels(processLabel)
		}
	}()

	// Release the network with the OLD settings before they are replaced:
	// the release needs to know which ports were published.
	if running && needsRestart {
		if err := c.stopLocked(ctx, container, labels, old, StopOptions{}); err != nil {
			return result, err
		}
		result.Restarted = true
	} else if networkChanged {
		// Not running, but an exited task may still hold its address.
		if err := c.releaseNetwork(ctx, container, old); err != nil {
			return result, err
		}
	}

	// Save the new spec and settings together, in one containerd update. The
	// writable filesystem (snapshot) is untouched, so no data is lost.
	err = container.Update(ctx,
		client.UpdateContainerOpts(client.WithNewSpec(c.specOptions(image, id, wanted.Args, wanted.Env, settings, processLabel, mountLabel)...)),
		func(_ context.Context, _ *client.Client, record *containers.Container) error {
			if record.Labels == nil {
				record.Labels = make(map[string]string)
			}
			record.Labels[settingsLabel] = settingsText
			if processLabel != "" {
				record.Labels[selinuxProcessLabel] = processLabel
				record.Labels[selinuxMountLabel] = mountLabel
			}
			return nil
		},
	)
	if err != nil {
		if allocatedSELinuxLabel {
			persisted, verifyErr := c.storedSELinuxLabelsMatch(ctx, id, processLabel, mountLabel)
			if verifyErr != nil {
				keepSELinuxLabel = true
				return result, fmt.Errorf("save container settings: %w; SELinux label reservation retained because persistence could not be verified: %v", err, verifyErr)
			}
			keepSELinuxLabel = persisted
		}
		if result.Restarted {
			return result, fmt.Errorf("the container was stopped, but its new settings could not be saved: %w", err)
		}
		return result, fmt.Errorf("save container settings: %w", err)
	}
	keepSELinuxLabel = true

	if result.Restarted {
		if err := c.startLocked(ctx, container, settings); err != nil {
			return result, fmt.Errorf("settings saved, but the container could not start again: %w", err)
		}
		return result, nil
	}
	if running && limitsChanged {
		// runc writes the new values into the container's cgroup right away.
		if err := task.Update(ctx, client.WithResources(linuxResources(settings))); err != nil {
			return result, fmt.Errorf("settings saved for the next start, but the running container could not be changed now: %w", err)
		}
		result.AppliedLive = true
	}
	if networkChanged {
		// A LAN static IP that was added or removed changes the host rules.
		if err := c.syncIsolation(ctx); err != nil {
			return result, fmt.Errorf("settings saved, but the isolation rules could not be updated: %w", err)
		}
	}
	return result, nil
}

// runningTask returns the container's task and whether its process is alive.
func runningTask(ctx context.Context, container client.Container) (client.Task, bool, error) {
	task, err := container.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read task: %w", err)
	}
	status, err := task.Status(ctx)
	if errdefs.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read task status: %w", err)
	}
	return task, status.Status != client.Stopped, nil
}

// linuxResources converts the limits in settings into the cgroup values runc
// applies to a running container.
func linuxResources(settings Settings) *specs.LinuxResources {
	memory := int64(settings.MemoryMiB) * 1024 * 1024
	quota := int64(-1) // -1 means "no CPU limit"
	if settings.CPUs > 0 {
		quota = int64(math.Round(settings.CPUs * cpuPeriod))
	}
	period := uint64(cpuPeriod)
	return &specs.LinuxResources{
		Memory: &specs.LinuxMemory{Limit: &memory},
		CPU:    &specs.LinuxCPU{Quota: &quota, Period: &period},
		Pids:   &specs.LinuxPids{Limit: int64(settings.PidsLimit)},
	}
}

// describeChanges lists, in words, what differs between the old and the new
// configuration. An empty list means "nothing to do".
func describeChanges(oldArgs []string, oldEnv map[string]string, old Settings, args []string, env map[string]string, settings Settings) []string {
	var changes []string
	add := func(changed bool, name string) {
		if changed {
			changes = append(changes, name)
		}
	}
	add(!slices.Equal(oldArgs, args), "command")
	add(!maps.Equal(oldEnv, env), "environment")
	add(old.Network != settings.Network, "network")
	add(!sameIPOrEmpty(old.StaticIP, settings.StaticIP), "static IP")
	add(!slices.Equal(old.Ports, settings.Ports), "published ports")
	add(!slices.Equal(old.Mounts, settings.Mounts), "storage mappings")
	add(old.Restart != settings.Restart, "restart policy")
	add(old.MemoryMiB != settings.MemoryMiB, "memory limit")
	add(old.CPUs != settings.CPUs, "CPU limit")
	add(old.PidsLimit != settings.PidsLimit, "process limit")
	return changes
}

// sameIPOrEmpty is like sameIP, but two empty values ("automatic") are equal too.
func sameIPOrEmpty(a, b string) bool {
	return (a == "" && b == "") || sameIP(a, b)
}
