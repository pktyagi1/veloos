// This file persists volume metadata and recovers interrupted creation,
// growth and deletion.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// volumeRecord adds internal recovery state to the public volume definition.
// The optional field keeps existing volumes.json files compatible.
type volumeRecord struct {
	VolumeSpec
	Deleting bool `json:"deleting,omitempty"`
}

// load reads volumes.json. Missing metadata is normal on a fresh install.
func (manager *volumeManager) load() error {
	data, err := os.ReadFile(manager.records)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read volume definitions: %w", err)
	}
	var volumes []volumeRecord
	if err := json.Unmarshal(data, &volumes); err != nil {
		return fmt.Errorf("decode volume definitions: %w", err)
	}
	for _, volume := range volumes {
		if err := validateVolumeSpec(volume.VolumeSpec); err != nil {
			return fmt.Errorf("invalid stored volume %q: %w", volume.Name, err)
		}
		if _, exists := manager.volumes[volume.Name]; exists {
			return fmt.Errorf("duplicate stored volume %q", volume.Name)
		}
		manager.volumes[volume.Name] = volume.VolumeSpec
		if volume.Deleting {
			manager.markDeleting(volume.Name)
		}
	}
	return nil
}

// creatingSuffix marks an image whose create has not been recorded yet.
const creatingSuffix = ".creating"

func (manager *volumeManager) creatingPath(name string) string {
	return filepath.Join(manager.images, name+creatingSuffix)
}

// markCreating durably records that create is about to make NAME's image,
// before the image exists. Only images with this marker and no record are
// ever removed by recovery.
func (manager *volumeManager) markCreating(name string) error {
	marker, err := os.OpenFile(manager.creatingPath(name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("mark volume %s as being created: %w", name, err)
	}
	if err := marker.Close(); err != nil {
		return fmt.Errorf("mark volume %s as being created: %w", name, err)
	}
	directory, err := os.Open(manager.images)
	if err != nil {
		return fmt.Errorf("sync volume image directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync volume image directory: %w", err)
	}
	return nil
}

// recoverInterruptedCreations removes what a create left behind when velod
// stopped before recording the volume: its mount, image and marker. A marker
// next to a recorded volume only means the final cleanup step was missed.
func (manager *volumeManager) recoverInterruptedCreations() error {
	entries, err := os.ReadDir(manager.images)
	if err != nil {
		return fmt.Errorf("read volume image directory: %w", err)
	}
	for _, entry := range entries {
		name, found := strings.CutSuffix(entry.Name(), creatingSuffix)
		if !found {
			continue
		}
		if _, recorded := manager.volumes[name]; !recorded {
			if err := manager.cleanupUncommittedVolume(name); err != nil {
				return fmt.Errorf("recover interrupted creation of volume %s: %w", name, err)
			}
		}
		if err := os.Remove(manager.creatingPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove creation marker of volume %s: %w", name, err)
		}
	}
	return nil
}

// A deletion is committed to volumes.json before the image is removed. If
// velod stops halfway through, finish only that already-requested deletion.
func (manager *volumeManager) recoverInterruptedDeletions(ctx context.Context) error {
	for name := range manager.deleting {
		if err := manager.finishVolumeDeletion(ctx, name); err != nil {
			return fmt.Errorf("recover interrupted volume deletion: %w", err)
		}
	}
	return nil
}

// recoverInterruptedGrowth finishes growth that velod did not record before it
// stopped. A volume that cannot be recovered stays recovery-required (offline
// to containers) and is reported, so it does not keep velod down.
func (manager *volumeManager) recoverInterruptedGrowth() {
	for name := range manager.volumes {
		if err := manager.recoverVolumeGrowth(context.Background(), name); err != nil {
			manager.markIncompleteGrowth(name)
			manager.recoveryProblems = append(manager.recoveryProblems, err)
		}
	}
}

// recoverVolumeGrowth handles an image that is larger than its recorded size:
// a resize stopped after extending it. Growth runs on the mounted filesystem
// (see growMountedLocked), so wherever it stopped the filesystem is consistent;
// mounting it and growing it again completes the resize.
func (manager *volumeManager) recoverVolumeGrowth(ctx context.Context, name string) error {
	const bytesPerMiB = int64(1024 * 1024)
	spec := manager.volumes[name]
	image := manager.imagePath(name)
	info, err := os.Stat(image)
	if err != nil {
		return fmt.Errorf("inspect volume %s image during recovery: %w", name, err)
	}
	oldSize := int64(spec.SizeMiB) * bytesPerMiB
	if info.Size()%bytesPerMiB != 0 {
		return fmt.Errorf("volume %s image size %d is not an exact MiB value", name, info.Size())
	}
	if info.Size() < oldSize {
		return fmt.Errorf("volume %s image is smaller than its recorded size of %d MiB", name, spec.SizeMiB)
	}
	if info.Size() > int64(maxVolumeMiB)*bytesPerMiB {
		return fmt.Errorf("volume %s image exceeds the maximum supported size of %d MiB", name, maxVolumeMiB)
	}
	if info.Size() == oldSize {
		delete(manager.incompleteGrowth, name)
		return nil
	}
	manager.markIncompleteGrowth(name)
	if err := manager.mountLocked(name); err != nil {
		return fmt.Errorf("mount volume %s to finish interrupted growth: %w", name, err)
	}
	if err := manager.growMountedLocked(ctx, name, info.Size()); err != nil {
		return fmt.Errorf("finish interrupted growth of volume %s: %w", name, err)
	}
	oldSpec := spec
	spec.SizeMiB = int(info.Size() / bytesPerMiB)
	manager.volumes[name] = spec
	if err := manager.saveLocked(); err != nil {
		manager.volumes[name] = oldSpec
		return fmt.Errorf("save recovered size of volume %s: %w", name, err)
	}
	delete(manager.incompleteGrowth, name)
	return nil
}

func (manager *volumeManager) markIncompleteGrowth(name string) {
	if manager.incompleteGrowth == nil {
		manager.incompleteGrowth = make(map[string]bool)
	}
	manager.incompleteGrowth[name] = true
}

func (manager *volumeManager) saveLocked() error {
	volumes := make([]volumeRecord, 0, len(manager.volumes))
	for _, volume := range manager.volumes {
		volumes = append(volumes, volumeRecord{VolumeSpec: volume, Deleting: manager.deleting[volume.Name]})
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })
	data, err := json.MarshalIndent(volumes, "", "  ")
	if err != nil {
		return fmt.Errorf("encode volume definitions: %w", err)
	}
	temporary := manager.records + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary volume definitions: %w", err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("write volume definitions: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync volume definitions: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close volume definitions: %w", err)
	}
	if err := os.Rename(temporary, manager.records); err != nil {
		return fmt.Errorf("save volume definitions: %w", err)
	}
	return nil
}

func (manager *volumeManager) markDeleting(name string) {
	if manager.deleting == nil {
		manager.deleting = make(map[string]bool)
	}
	manager.deleting[name] = true
}
