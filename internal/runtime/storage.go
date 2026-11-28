// This file owns the managed-volume lifecycle and the volumeManager state.
//
// Managed volumes are sparse regular files containing ext4 filesystems. Each
// file is mounted through Linux's loop-device support, so its filesystem
// capacity is limited to the configured virtual size without reserving that
// space on the host up front. Host-folder mounts are also supported, but they
// deliberately do not have a size limit: their capacity is controlled by the
// host filesystem.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/containerd/errdefs"
	"golang.org/x/sys/unix"
)

// volumeManager owns the metadata and loop-mounted filesystems for volumes.
// Its lock protects the map while API reads and lifecycle operations overlap.
type volumeManager struct {
	root             string
	images           string
	mounts           string
	records          string
	mu               sync.Mutex
	volumes          map[string]VolumeSpec
	incompleteGrowth map[string]bool
	deleting         map[string]bool
	// recoveryProblems lists volumes that startup could not recover. They
	// stay recovery-required while velod serves everything else.
	recoveryProblems []error
}

// newVolumeManager loads persisted definitions and reattaches filesystems
// after reboot, when Linux has discarded the old loop devices and mounts.
func newVolumeManager(root string) (*volumeManager, error) {
	if root == "" {
		return nil, fmt.Errorf("storage directory is required")
	}
	manager := &volumeManager{
		root:             root,
		images:           filepath.Join(root, "images"),
		mounts:           filepath.Join(root, "mounts"),
		records:          filepath.Join(root, "volumes.json"),
		volumes:          make(map[string]VolumeSpec),
		incompleteGrowth: make(map[string]bool),
		deleting:         make(map[string]bool),
	}
	for _, directory := range []string{manager.root, manager.images, manager.mounts} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("prepare storage directory %s: %w", directory, err)
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			return nil, fmt.Errorf("protect storage directory %s: %w", directory, err)
		}
	}
	if err := manager.load(); err != nil {
		return nil, err
	}
	if err := manager.recoverInterruptedCreations(); err != nil {
		return nil, err
	}
	if err := manager.recoverInterruptedDeletions(context.Background()); err != nil {
		return nil, err
	}
	manager.recoverInterruptedGrowth()
	for name := range manager.volumes {
		if manager.incompleteGrowth[name] {
			continue
		}
		if err := manager.ensureMountedLocked(name); err != nil {
			return nil, fmt.Errorf("mount volume %s: %w", name, err)
		}
	}
	return manager, nil
}

func (manager *volumeManager) create(ctx context.Context, spec VolumeSpec) error {
	if err := validateVolumeSpec(spec); err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if _, exists := manager.volumes[spec.Name]; exists {
		return fmt.Errorf("%w: volume %s already exists", errdefs.ErrAlreadyExists, spec.Name)
	}

	image := manager.imagePath(spec.Name)
	// An image this create did not make may hold someone's data, so it is
	// reported, never reused or removed.
	if _, err := os.Lstat(image); err == nil {
		return fmt.Errorf("%w: storage image for %s already exists; inspect %s before removing it", errdefs.ErrAlreadyExists, spec.Name, image)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect volume image: %w", err)
	}
	if err := manager.markCreating(spec.Name); err != nil {
		return err
	}
	file, err := os.OpenFile(image, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if removeErr := os.Remove(manager.creatingPath(spec.Name)); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: storage image for %s already exists; inspect %s before removing it", errdefs.ErrAlreadyExists, spec.Name, image)
		}
		return fmt.Errorf("create volume image: %w", err)
	}
	failAndClean := func(cause error) error {
		if cleanupErr := manager.cleanupUncommittedVolume(spec.Name); cleanupErr != nil {
			// The marker stays, so the next velod start retries the cleanup.
			return errors.Join(cause, fmt.Errorf("clean up incomplete volume %s: %w", spec.Name, cleanupErr))
		}
		if err := os.Remove(manager.creatingPath(spec.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("remove creation marker of volume %s: %w", spec.Name, err))
		}
		return cause
	}
	size := int64(spec.SizeMiB) * 1024 * 1024
	if err := resizeSparseImage(file, size); err != nil {
		return failAndClean(errors.Join(
			fmt.Errorf("set %d MiB virtual volume size: %w", spec.SizeMiB, err),
			file.Close(),
		))
	}
	if err := file.Close(); err != nil {
		return failAndClean(fmt.Errorf("close volume image: %w", err))
	}
	if err := runStorageCommand(ctx, "mkfs.ext4", "-F", "-q", "-m", "0", image); err != nil {
		return failAndClean(fmt.Errorf("format volume: %w", err))
	}
	if err := manager.ensureMountedLocked(spec.Name); err != nil {
		return failAndClean(err)
	}
	// Set initial access once, without resetting user-chosen permissions on
	// every later remount or resize.
	if err := os.Chmod(manager.mountPath(spec.Name), 0o777); err != nil {
		return failAndClean(fmt.Errorf("set initial volume root permissions: %w", err))
	}
	manager.volumes[spec.Name] = spec
	if err := manager.saveLocked(); err != nil {
		delete(manager.volumes, spec.Name)
		return failAndClean(fmt.Errorf("save new volume metadata: %w", err))
	}
	// The volume is recorded. A marker left behind (crash or error here) is
	// harmless: recovery sees the record and only removes the marker.
	_ = os.Remove(manager.creatingPath(spec.Name))
	return nil
}

// cleanupUncommittedVolume removes a failed create without unlinking an image
// that is still mounted. Errors are returned so callers cannot mistake an
// orphaned image or mount for a complete rollback.
func (manager *volumeManager) cleanupUncommittedVolume(name string) error {
	mountPath := manager.mountPath(name)
	mounted, err := isMountPoint(mountPath)
	if err != nil {
		return err
	}
	if mounted {
		if err := runStorageCommand(context.Background(), "umount", mountPath); err != nil {
			return fmt.Errorf("unmount incomplete volume: %w", err)
		}
	}
	if err := os.Remove(manager.imagePath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove incomplete volume image: %w", err)
	}
	if err := os.Remove(mountPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove incomplete volume mount point: %w", err)
	}
	return nil
}

func (manager *volumeManager) list() ([]VolumeInfo, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	result := make([]VolumeInfo, 0, len(manager.volumes))
	for _, spec := range manager.volumes {
		switch {
		case manager.deleting[spec.Name]:
			result = append(result, VolumeInfo{VolumeSpec: spec, Status: "deletion-pending"})
			continue
		case manager.incompleteGrowth[spec.Name]:
			result = append(result, VolumeInfo{VolumeSpec: spec, Status: "recovery-required"})
			continue
		}
		if err := manager.ensureMountedLocked(spec.Name); err != nil {
			return nil, fmt.Errorf("volume %s is unavailable: %w", spec.Name, err)
		}
		var stats unix.Statfs_t
		if err := unix.Statfs(manager.mountPath(spec.Name), &stats); err != nil {
			return nil, fmt.Errorf("read volume %s usage: %w", spec.Name, err)
		}
		blockSize := uint64(stats.Bsize)
		used := (stats.Blocks - stats.Bfree) * blockSize
		available := stats.Bavail * blockSize
		result = append(result, VolumeInfo{
			VolumeSpec:     spec,
			Status:         "ready",
			UsedBytes:      &used,
			AvailableBytes: &available,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func (manager *volumeManager) resize(ctx context.Context, name string, sizeMiB int) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	spec, exists := manager.volumes[name]
	if !exists {
		return fmt.Errorf("%w: volume %s not found", errdefs.ErrNotFound, name)
	}
	if manager.deleting[name] {
		return fmt.Errorf("%w: deletion of volume %s is pending; retry the deletion", errdefs.ErrFailedPrecondition, name)
	}
	if manager.incompleteGrowth[name] {
		if err := manager.recoverVolumeGrowth(ctx, name); err != nil {
			return fmt.Errorf("recover previous growth before resizing: %w", err)
		}
		spec = manager.volumes[name]
	}
	if sizeMiB < spec.SizeMiB {
		return fmt.Errorf("%w: volume size cannot be reduced; create a larger volume and copy the data", errdefs.ErrInvalidArgument)
	}
	if sizeMiB > maxVolumeMiB {
		return fmt.Errorf("%w: volume size must not exceed %d MiB", errdefs.ErrInvalidArgument, maxVolumeMiB)
	}
	if sizeMiB == spec.SizeMiB {
		return manager.ensureMountedLocked(name)
	}
	if err := manager.ensureMountedLocked(name); err != nil {
		return err
	}
	image := manager.imagePath(name)
	if err := manager.growMountedLocked(ctx, name, int64(sizeMiB)*1024*1024); err != nil {
		info, statErr := os.Stat(image)
		if statErr == nil && info.Size() == int64(spec.SizeMiB)*1024*1024 {
			return err
		}
		// The image may have grown, so the record no longer matches it.
		manager.markIncompleteGrowth(name)
		return errors.Join(fmt.Errorf("%w; volume %s needs recovery: retry the resize or restart velod", err, name), statErr)
	}
	grown := spec
	grown.SizeMiB = sizeMiB
	manager.volumes[name] = grown
	if err := manager.saveLocked(); err != nil {
		manager.volumes[name] = spec
		manager.markIncompleteGrowth(name)
		return fmt.Errorf("volume filesystem grew to %d MiB but saving its metadata failed; volume %s needs recovery: retry the resize or restart velod: %w", sizeMiB, name, err)
	}
	return nil
}

func (manager *volumeManager) delete(ctx context.Context, name string) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if _, exists := manager.volumes[name]; !exists {
		return fmt.Errorf("%w: volume %s not found", errdefs.ErrNotFound, name)
	}
	if manager.deleting[name] {
		return manager.finishVolumeDeletion(ctx, name)
	}
	if _, err := os.Stat(manager.imagePath(name)); err != nil {
		return fmt.Errorf("inspect volume image before deleting it: %w", err)
	}
	mountPath := manager.mountPath(name)
	mounted, err := isMountPoint(mountPath)
	if err != nil {
		return err
	}
	if mounted {
		if err := runStorageCommand(ctx, "umount", mountPath); err != nil {
			return fmt.Errorf("%w: volume is mounted or busy: %v", errdefs.ErrFailedPrecondition, err)
		}
	}
	manager.markDeleting(name)
	if err := manager.saveLocked(); err != nil {
		delete(manager.deleting, name)
		cause := fmt.Errorf("save deletion intent for volume %s: %w", name, err)
		if mounted {
			if mountErr := manager.ensureMountedLocked(name); mountErr != nil {
				cause = errors.Join(cause, fmt.Errorf("reattach volume after failed deletion: %w", mountErr))
			}
		}
		return cause
	}
	return manager.finishVolumeDeletion(ctx, name)
}

// finishVolumeDeletion can safely be retried if the process stopped after
// unmounting, deleting the image, or committing the deletion intent.
func (manager *volumeManager) finishVolumeDeletion(ctx context.Context, name string) error {
	mountPath := manager.mountPath(name)
	mounted, err := isMountPoint(mountPath)
	if err != nil {
		return fmt.Errorf("deletion of volume %s is pending: %w", name, err)
	}
	if mounted {
		if err := runStorageCommand(ctx, "umount", mountPath); err != nil {
			return fmt.Errorf("deletion of volume %s is pending; unmount failed: %w", name, err)
		}
	}
	if err := os.Remove(mountPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("deletion of volume %s is pending; remove mount point: %w", name, err)
	}
	if err := os.Remove(manager.imagePath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("deletion of volume %s is pending; remove image: %w", name, err)
	}
	spec := manager.volumes[name]
	delete(manager.volumes, name)
	delete(manager.deleting, name)
	if err := manager.saveLocked(); err != nil {
		manager.volumes[name] = spec
		manager.markDeleting(name)
		return fmt.Errorf("volume %s data was removed, but deletion metadata is pending: %w", name, err)
	}
	delete(manager.incompleteGrowth, name)
	return nil
}
