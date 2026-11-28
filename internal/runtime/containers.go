// This file manages container records, ownership checks and create/delete.
package runtime

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"os"
	"sort"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
)

// List returns every VeloOS-managed container, sorted by name.
func (c *Containerd) List(ctx context.Context) ([]Container, error) {
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	// make(..., 0, n) creates an empty slice with room for n items, which avoids
	// repeatedly growing the slice inside the loop.
	result := make([]Container, 0, len(containers))
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			return nil, fmt.Errorf("read container %s: %w", container.ID(), err)
		}
		// Skip anything we did not create (see ownerLabel).
		if info.Labels[ownerLabel] != "true" {
			continue
		}
		item, err := c.summarize(ctx, container, info.Image, info.Labels)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}

	// Sort by name so the console shows a stable order on every refresh.
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

// summarize builds the console's view of one managed container: its settings,
// the state of its task and any operation in progress. List and Inspect share it.
func (c *Containerd) summarize(ctx context.Context, container client.Container, image string, labels map[string]string) (Container, error) {
	settings, err := decodeSettings(labels)
	if err != nil {
		return Container{}, fmt.Errorf("container %s: %w", container.ID(), err)
	}

	// Until we find a task, assume the container has never been started.
	item := Container{
		ID: container.ID(), Image: image, ImageReference: labels[imageReferenceLabel],
		App: labels[appLabel], Status: "created", Restarts: c.restartCount(container.ID()),
		Operation: c.operation(container.ID()), Settings: settings,
	}
	// Containers from before restart policies existed have no desired label.
	item.Desired = labels[desiredLabel]
	if item.Desired == "" {
		item.Desired = desiredStopped
	}

	// Passing nil means "do not attach to the task's input/output streams".
	task, err := container.Task(ctx, nil)
	switch {
	case errdefs.IsNotFound(err):
		// No task: the container exists but is not running. Keep "created".
	case err != nil:
		return Container{}, fmt.Errorf("read task %s: %w", container.ID(), err)
	default:
		status, err := task.Status(ctx)
		if errdefs.IsNotFound(err) {
			// The supervisor deleted the exited task between the two
			// calls above (List does not hold the mutation lock). Treat
			// it as "no task" instead of failing the whole listing.
			break
		}
		if err != nil {
			return Container{}, fmt.Errorf("read task status %s: %w", container.ID(), err)
		}
		item.Status, item.PID = string(status.Status), task.Pid()
		if status.Status == client.Stopped {
			code := status.ExitStatus
			item.ExitCode = &code
		} else {
			item.IP = labels[ipLabel]
		}
	}
	return item, nil
}

// Create downloads the image (if needed) and saves a new container definition.
// It does NOT start the container; the user does that separately with Start.
func (c *Containerd) Create(ctx context.Context, request CreateRequest) error {
	if err := ValidateCreate(request); err != nil {
		// Wrapping errdefs.ErrInvalidArgument lets the HTTP layer recognise this
		// as the user's mistake and answer "400 Bad Request".
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	request = request.withDefaults()

	// Lock now, and unlock automatically when this function returns ("defer").
	c.mutation.Lock()
	defer c.mutation.Unlock()

	// Refuse duplicate names. LoadContainer succeeding means the name is taken.
	if _, err := c.client.LoadContainer(ctx, request.ID); err == nil {
		return fmt.Errorf("%w: container name already exists", errdefs.ErrAlreadyExists)
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("check container name: %w", err)
	}
	// Check the network choice now rather than at the first Start.
	if err := c.checkNetworkChoice(request.Settings); err != nil {
		return err
	}
	if err := c.checkClaims(ctx, request.ID, request.Settings); err != nil {
		return err
	}
	mounts, err := c.validateStorageMounts(request.Mounts)
	if err != nil {
		return err
	}
	request.Mounts = mounts
	if err := c.checkSELinuxMountClaims(ctx, request.ID, request.Mounts); err != nil {
		return err
	}
	settingsText, err := encodeSettings(request.Settings)
	if err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	if err := c.reserveStoredSELinuxLabels(ctx); err != nil {
		return err
	}
	processLabel, mountLabel, err := allocateSELinuxLabels()
	if err != nil {
		return err
	}
	keepSELinuxLabel := false
	defer func() {
		if !keepSELinuxLabel {
			releaseSELinuxLabels(processLabel)
		}
	}()

	// Pull downloads the image layers; WithPullUnpack also extracts them so they
	// can be used as a filesystem.
	image, err := c.pullImage(ctx, request.Image, true)
	if err != nil {
		return fmt.Errorf("pull and unpack image: %w", err)
	}

	containerLabels := map[string]string{
		ownerLabel:          "true",
		settingsLabel:       settingsText,
		desiredLabel:        desiredStopped,
		imageReferenceLabel: request.Image,
	}
	if processLabel != "" {
		containerLabels[selinuxProcessLabel] = processLabel
		containerLabels[selinuxMountLabel] = mountLabel
	}
	if request.App != "" {
		containerLabels[appLabel] = request.App
	}
	_, err = c.client.NewContainer(ctx, request.ID,
		client.WithImage(image),
		// The snapshot is the container's private, writable copy of the image
		// filesystem. A random suffix keeps the name unique, so retrying after an
		// interrupted attempt cannot collide with a leftover snapshot that
		// containerd has not cleaned up yet.
		client.WithNewSnapshot(request.ID+"-"+rand.Text(), image),
		client.WithNewSpec(c.specOptions(image, request.ID, request.Args, request.Env, request.Settings, processLabel, mountLabel)...),
		client.WithContainerLabels(containerLabels),
	)
	if err != nil {
		if processLabel != "" {
			persisted, verifyErr := c.storedSELinuxLabelsMatch(ctx, request.ID, processLabel, mountLabel)
			if verifyErr != nil {
				keepSELinuxLabel = true
				return fmt.Errorf("create container: %w; SELinux label reservation retained because persistence could not be verified: %v", err, verifyErr)
			}
			keepSELinuxLabel = persisted
		}
		return fmt.Errorf("create container: %w", err)
	}
	keepSELinuxLabel = true
	return nil
}

// managedContainer loads a container by name, but only if VeloOS owns it.
// It also returns the container's labels, which hold its Settings.
// Every operation that targets one container goes through this helper, so the
// safety checks live in exactly one place.
func (c *Containerd) managedContainer(ctx context.Context, id string) (client.Container, map[string]string, error) {
	// Validate the name first: it is later used to build a file path.
	if !idPattern.MatchString(id) {
		return nil, nil, fmt.Errorf("%w: invalid container name", errdefs.ErrInvalidArgument)
	}
	container, err := c.client.LoadContainer(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("load container: %w", err)
	}
	labels, err := container.Labels(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read container ownership: %w", err)
	}
	if labels[ownerLabel] != "true" {
		return nil, nil, fmt.Errorf("%w: container is not managed by VeloOS", errdefs.ErrPermissionDenied)
	}
	return container, labels, nil
}

// setLabels updates some labels of a container and leaves the others alone.
func (c *Containerd) setLabels(ctx context.Context, container client.Container, labels map[string]string) error {
	if _, err := container.SetLabels(ctx, labels); err != nil {
		return fmt.Errorf("update container labels: %w", err)
	}
	return nil
}

// Delete permanently removes a stopped container, its writable filesystem
// (snapshot), its log file and its generated files. A running container must
// be stopped first.
func (c *Containerd) Delete(ctx context.Context, id string) error {
	done, err := c.beginOperation(id, OperationDeleting)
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
	if err := clearExitedTask(ctx, container, "stop the container before deleting it"); err != nil {
		return err
	}
	return c.deleteStopped(ctx, container, labels, settings)
}

// deleteStopped removes a container that has no task. The caller must hold
// c.mutation.
//
// containerd's WithSnapshotCleanup removes the snapshot before the container
// record, so a crash in between would leave a container that can never start.
// The container is therefore marked with deletingLabel before anything is
// removed, and its logs and generated files go before the record: after a
// crash it is either still marked, and RecoverInterruptedDeletions or the
// supervisor finishes the deletion, or completely gone.
func (c *Containerd) deleteStopped(ctx context.Context, container client.Container, labels map[string]string, settings Settings) error {
	id := container.ID()
	// The process may have exited on its own without the network being
	// released yet (for example while velod was not running), so release it here.
	if err := c.releaseNetwork(ctx, container, settings); err != nil {
		return err
	}
	if labels[deletingLabel] != "true" {
		if err := c.setLabels(ctx, container, map[string]string{deletingLabel: "true"}); err != nil {
			return err
		}
	}
	// A missing log file is fine (the container may never have been started).
	if err := c.removeLogs(id); err != nil {
		return fmt.Errorf("remove container logs: %w", err)
	}
	if err := os.RemoveAll(c.containerStateDirectory(id)); err != nil {
		return fmt.Errorf("remove container generated files: %w", err)
	}
	// WithSnapshotCleanup removes the snapshot together with the container, so
	// no orphaned filesystem is left taking up disk space.
	if err := container.Delete(ctx, client.WithSnapshotCleanup); err != nil {
		return fmt.Errorf("delete container and snapshot: %w", err)
	}
	releaseSELinuxLabels(labels[selinuxProcessLabel])
	c.forgetState(id)
	// A deleted LAN container's static IP no longer needs protecting.
	if settings.StaticIP != "" {
		if err := c.syncIsolation(ctx); err != nil {
			return fmt.Errorf("container deleted, but the isolation rules could not be updated: %w", err)
		}
	}
	return nil
}

// RecoverInterruptedDeletions finishes deleting the containers whose deletion
// was interrupted, for example by a crash or power cut. velod calls it before
// serving the API; the supervisor retries any that fail here.
func (c *Containerd) RecoverInterruptedDeletions(ctx context.Context, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, supervisePassTime)
	defer cancel()
	c.mutation.Lock()
	defer c.mutation.Unlock()

	containers, err := c.client.Containers(ctx)
	if err != nil {
		logger.Warn("cannot check for interrupted container deletions", "error", err)
		return
	}
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil || labels[ownerLabel] != "true" || labels[deletingLabel] != "true" {
			continue // the supervisor reports unreadable containers
		}
		if err := c.finishDeletion(ctx, container, labels); err != nil {
			logger.Warn("could not finish interrupted container deletion", "container", container.ID(), "error", err)
			continue
		}
		logger.Info("finished interrupted container deletion", "container", container.ID())
	}
}

// finishDeletion completes the deletion of a container marked with
// deletingLabel. The caller must hold c.mutation.
func (c *Containerd) finishDeletion(ctx context.Context, container client.Container, labels map[string]string) error {
	settings, err := decodeSettings(labels)
	if err != nil {
		return err
	}
	if err := clearExitedTask(ctx, container, "a container marked for deletion is running"); err != nil {
		return err
	}
	return c.deleteStopped(ctx, container, labels, settings)
}
