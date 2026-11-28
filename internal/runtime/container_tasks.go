// This file manages task start/stop and cleanup, preserving lifecycle lock order.
package runtime

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/selinux/go-selinux"
)

// clearExitedTask prepares a container for Start or Delete.
//
// containerd keeps the record of a finished task until someone deletes it.
// This helper removes such a finished task. If the task is still running it
// refuses and returns busyMessage, because silently killing it would be
// surprising. If there is no task at all, there is nothing to do.
func clearExitedTask(ctx context.Context, container client.Container, busyMessage string) error {
	task, err := container.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return nil // no task, nothing to clean up
	}
	if err != nil {
		return fmt.Errorf("read existing task: %w", err)
	}
	status, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("read task status: %w", err)
	}
	if status.Status != client.Stopped {
		// ErrFailedPrecondition means "not allowed in the current state";
		// the HTTP layer turns it into "409 Conflict".
		return fmt.Errorf("%w: %s", errdefs.ErrFailedPrecondition, busyMessage)
	}
	if _, err := task.Delete(ctx); err != nil {
		return fmt.Errorf("remove exited task: %w", err)
	}
	return nil
}

// Start runs the container. This is the user's explicit request, so it also
// records "running" as the desired state for the restart policy.
func (c *Containerd) Start(ctx context.Context, id string) error {
	done, err := c.beginOperation(id, OperationStarting)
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
	return c.startLocked(ctx, container, settings)
}

// startLocked is the user-requested start shared by Start, Restart and
// Update. The caller must hold c.mutation.
func (c *Containerd) startLocked(ctx context.Context, container client.Container, settings Settings) error {
	id := container.ID()
	// A manual start begins with a clean slate: no earlier failures or delays.
	c.forgetState(id)
	if err := c.startTask(ctx, container, settings); err != nil {
		return err
	}
	c.updateState(id, func(state *restartState) { state.started = time.Now() })
	return c.setLabels(ctx, container, map[string]string{desiredLabel: desiredRunning, stoppedByUserLabel: ""})
}

// startTask does the real work of starting a container: prepare its files,
// create the task, connect the network, then let the process run.
// Both Start and the supervisor use it. The caller must hold c.mutation.
func (c *Containerd) startTask(ctx context.Context, container client.Container, settings Settings) error {
	id := container.ID()
	// Reattach managed filesystems after reboot and reject host folders that
	// have disappeared before containerd tries to bind-mount either source.
	if err := c.validateStoredStorageMounts(settings.Mounts); err != nil {
		return fmt.Errorf("prepare container storage: %w", err)
	}
	if err := validateEnforcingMountPolicies(settings.Mounts, selinux.EnforceMode() == selinux.Enforcing); err != nil {
		return err
	}
	// A container can only have one task. Remove a previous, finished task first.
	if err := clearExitedTask(ctx, container, "container already has an active task"); err != nil {
		return err
	}
	if err := c.reserveStoredSELinuxLabels(ctx); err != nil {
		return err
	}
	_, mountLabel, err := c.ensureSELinuxLabels(ctx, container, settings)
	if err != nil {
		return err
	}
	// Work out the network configuration before creating anything, so a
	// problem (missing plugin, port in use, deleted VLAN parent) stops here.
	attach := settings.Network != NetworkNone
	var spec NetworkSpec
	var config []byte
	if attach {
		var err error
		if spec, config, err = c.prepareAttach(settings); err != nil {
			return err
		}
	}

	// Make sure the log file exists with owner-only permissions (0600) before
	// containerd opens it. O_APPEND keeps logs from previous runs.
	path := c.logPath(id)
	c.logLock.Lock()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	c.logLock.Unlock()
	if err != nil {
		return fmt.Errorf("prepare container log: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close container log: %w", err)
	}

	// The bind-mounted files must exist before the task is created.
	// resolv.conf is regenerated on every start in case the host's DNS changed.
	if err := c.writeGeneratedFile(id, "resolv.conf", containerResolvConf()); err != nil {
		return err
	}
	if err := c.writeGeneratedFile(id, "hosts", containerHosts(id, "")); err != nil {
		return err
	}
	if err := c.relabelContainerStorage(id, settings.Mounts, mountLabel); err != nil {
		return err
	}

	// cio.LogFile tells containerd's helper process (the "shim") to write the
	// container's output straight to this file. Because the shim writes it, not
	// velod, the container keeps running and logging even if velod restarts.
	// superviseLogs periodically copies and truncates this same inode.
	//
	// NewTask creates the process but keeps it paused before the app starts.
	task, err := container.NewTask(ctx, cio.LogFile(path))
	if err != nil {
		return fmt.Errorf("create task: %w", err)
	}

	// If anything fails, cleanup must outlive a cancelled request while
	// retaining its containerd namespace and other context values.
	pinnedPath := "" // set below once the network namespace is pinned
	undo := func(cause error, networkAttached bool) error {
		cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		var problems []error
		if networkAttached {
			if err := c.detachPinned(cleanupContext, id, pinnedPath, config, settings.Ports); err != nil {
				problems = append(problems, err)
			}
			if err := c.setLabels(cleanupContext, container, attachedLabelsCleared); err != nil {
				problems = append(problems, err)
			}
		}
		// WithProcessKill stops the paused process before deleting the task.
		if _, err := task.Delete(cleanupContext, client.WithProcessKill); err != nil {
			problems = append(problems, err)
		}
		if len(problems) > 0 {
			return fmt.Errorf("%w; cleanup also failed: %v", cause, problems)
		}
		return cause
	}

	if attach {
		// "Pin" the paused process's network namespace by bind-mounting it to
		// a file under netnsDirectory. Unlike /proc/<pid>/ns/net, the pinned
		// file stays valid after the process exits, so Detach can always
		// clean up completely. The path is saved in a label so the cleanup
		// still works after velod itself restarts.
		if err := os.MkdirAll(c.netnsDirectory, 0o755); err != nil {
			return undo(fmt.Errorf("prepare netns directory: %w", err), false)
		}
		pinned, err := netns.NewNetNSFromPID(c.netnsDirectory, task.Pid())
		if err != nil {
			return undo(fmt.Errorf("pin network namespace: %w", err), false)
		}
		pinnedPath = pinned.GetPath()
		// Save the namespace and configuration BEFORE attaching, so the
		// network can always be released, even if velod crashes right now.
		if err := c.setLabels(ctx, container, map[string]string{netnsLabel: pinnedPath, networkConfigLabel: string(config)}); err != nil {
			return undo(err, true)
		}
		ip, err := c.network.Attach(ctx, id, pinnedPath, config, settings.Ports)
		if err != nil {
			// Attach may have done part of its work before failing, so detach too.
			return undo(err, true)
		}
		if err := c.writeGeneratedFile(id, "hosts", containerHosts(id, ip)); err != nil {
			return undo(err, true)
		}
		if err := c.setLabels(ctx, container, map[string]string{ipLabel: ip}); err != nil {
			return undo(err, true)
		}
		// Install the isolation rules before the app's first instruction: the
		// host's rules (the bridge plugin may just have added its own), and
		// for a LAN container also the rules inside its namespace. Never start
		// a container whose network could not be isolated.
		if err := c.syncIsolation(ctx); err != nil {
			return undo(fmt.Errorf("isolate network %s: %w", spec.Name, err), true)
		}
	}

	if err := task.Start(ctx); err != nil {
		return undo(fmt.Errorf("start task: %w", err), attach)
	}
	return nil
}

// Stop ends a running container. By default it shuts down gracefully: first
// politely (SIGTERM), then forcefully (SIGKILL) if the process has not exited
// after stopGracePeriod. With options.Force it kills at once ("power off").
func (c *Containerd) Stop(ctx context.Context, id string, options StopOptions) error {
	operation := OperationStopping
	if options.Force {
		operation = OperationKilling
		// "Power off" during a slow "Shut down": kill now instead of refusing.
		if c.operation(id) == OperationStopping {
			return c.escalateStop(ctx, id)
		}
	}
	done, err := c.beginOperation(id, operation)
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
	return c.stopLocked(ctx, container, labels, settings, options)
}

// stopLocked is the user-requested stop shared by Stop, Restart and Update.
// The caller must hold c.mutation.
func (c *Containerd) stopLocked(ctx context.Context, container client.Container, labels map[string]string, settings Settings, options StopOptions) error {
	id := container.ID()
	task, err := container.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		// No process, but the supervisor may be about to restart it (for
		// example after a reboot). Cancelling that restart is a valid "stop".
		if labels[desiredLabel] == desiredRunning {
			c.forgetState(id)
			if err := c.setLabels(ctx, container, map[string]string{desiredLabel: desiredStopped, stoppedByUserLabel: "true"}); err != nil {
				return err
			}
			return c.releaseNetwork(ctx, container, settings)
		}
		return fmt.Errorf("%w: container has no active task", errdefs.ErrFailedPrecondition)
	}
	if err != nil {
		return fmt.Errorf("read task: %w", err)
	}
	status, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("read task status: %w", err)
	}
	if status.Status != client.Stopped && status.Status != client.Running {
		// For example "paused": we do not handle that state yet.
		return fmt.Errorf("%w: stop requires a running or exited task", errdefs.ErrFailedPrecondition)
	}

	// Record the user's wish FIRST, so the supervisor will not restart the
	// container while we are stopping it.
	if err := c.setLabels(ctx, container, map[string]string{desiredLabel: desiredStopped, stoppedByUserLabel: "true"}); err != nil {
		return err
	}
	c.forgetState(id)

	// If the task has already exited by itself we skip the signals and just
	// remove it below.
	if status.Status == client.Running {
		// Start watching for the exit BEFORE sending the signal. Otherwise a
		// process that exits very quickly could finish before we start watching,
		// and we would wait forever.
		exited, err := task.Wait(ctx)
		if err != nil {
			return fmt.Errorf("watch task exit: %w", err)
		}

		// SIGTERM asks the program to shut down cleanly; SIGKILL (Force)
		// ends it immediately and cannot be ignored. WithKillAll sends the
		// signal to every process in the container, not just the main one.
		signal := syscall.SIGTERM
		if options.Force {
			signal = syscall.SIGKILL
		}
		if err := task.Kill(ctx, signal, client.WithKillAll); err != nil {
			return fmt.Errorf("send termination signal: %w", err)
		}

		timer := time.NewTimer(stopGracePeriod)
		defer timer.Stop()

		// "select" waits for whichever of these happens first.
		select {
		case result := <-exited: // the process exited by itself
			if err := result.Error(); err != nil {
				return fmt.Errorf("observe task exit: %w", err)
			}
		case <-ctx.Done(): // the caller gave up (timeout or cancelled request)
			return ctx.Err()
		case <-timer.C: // grace period over: force it with SIGKILL, which cannot be ignored
			if err := task.Kill(ctx, syscall.SIGKILL, client.WithKillAll); err != nil {
				return fmt.Errorf("force task termination: %w", err)
			}
			select {
			case result := <-exited:
				if err := result.Error(); err != nil {
					return fmt.Errorf("observe forced task exit: %w", err)
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	// Remove the finished task so the container returns to the "created" state
	// and can be started again later.
	if _, err := task.Delete(ctx); err != nil {
		return fmt.Errorf("remove stopped task: %w", err)
	}
	// Give the IP address and published ports back.
	return c.releaseNetwork(ctx, container, settings)
}
