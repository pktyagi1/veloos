// This file resolves mount sources and manages sparse images and filesystems.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/containerd/errdefs"
	"golang.org/x/sys/unix"
)

// resolveMountSources checks existing host directories and stores their real
// path, so changing a symlink later cannot redirect a container's host mount.
func resolveMountSources(mounts []VolumeMount) ([]VolumeMount, error) {
	if err := validateMountDefinitions(mounts); err != nil {
		return nil, err
	}
	result := append([]VolumeMount(nil), mounts...)
	for index := range result {
		mount := &result[index]
		if mount.Type != "host_path" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("mapping %d: resolve host folder: %w", index+1, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("mapping %d: inspect host folder: %w", index+1, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("mapping %d: host path must be a directory", index+1)
		}
		if isProtectedHostPath(resolved) {
			return nil, fmt.Errorf("mapping %d: mounting %s is not allowed", index+1, resolved)
		}
		if mount.ReadOnly {
			if err := checkReadOnlySource(resolved); err != nil {
				return nil, fmt.Errorf("mapping %d: %w", index+1, err)
			}
		}
		mount.Source = resolved
	}
	return result, nil
}

func (manager *volumeManager) imagePath(name string) string {
	return filepath.Join(manager.images, name+".ext4")
}

func (manager *volumeManager) mountPath(name string) string {
	return filepath.Join(manager.mounts, name)
}

// path returns the host directory that containerd bind-mounts into a task.
func (manager *volumeManager) path(name string) string {
	return manager.mountPath(name)
}

func (manager *volumeManager) ensureMountedLocked(name string) error {
	if manager.deleting[name] {
		return fmt.Errorf("%w: deletion of volume %s is pending; retry the deletion", errdefs.ErrFailedPrecondition, name)
	}
	if manager.incompleteGrowth[name] {
		return fmt.Errorf("%w: volume %s needs recovery after an incomplete growth; retry the resize or restart velod to recover it", errdefs.ErrFailedPrecondition, name)
	}
	return manager.mountLocked(name)
}

// mountLocked attaches a volume's filesystem without the recovery checks, so
// growth recovery can mount the volume it is about to finish growing.
func (manager *volumeManager) mountLocked(name string) error {
	image := manager.imagePath(name)
	mountPath := manager.mountPath(name)
	if _, err := os.Stat(image); err != nil {
		return fmt.Errorf("volume image is unavailable: %w", err)
	}
	if err := os.MkdirAll(mountPath, 0o700); err != nil {
		return fmt.Errorf("prepare mount point: %w", err)
	}
	mounted, err := isMountPoint(mountPath)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}
	command := exec.Command("mount", "-o", "loop,nosuid,nodev", image, mountPath)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("mount ext4 volume (requires root and loop-device support): %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func isMountPoint(path string) (bool, error) {
	mounts, err := readMountPoints()
	if err != nil {
		return false, err
	}
	for _, mount := range mounts {
		if mount == path {
			return true, nil
		}
	}
	return false, nil
}

func readMountPoints() ([]string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("read Linux mount table: %w", err)
	}
	return parseMountPoints(data), nil
}

func parseMountPoints(data []byte) []string {
	var mounts []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 {
			mounts = append(mounts, unescapeMountField(fields[4]))
		}
	}
	return mounts
}

// A recursive bind can contain separately mounted filesystems that are not
// made read-only by the top-level "ro" option. Refuse those sources rather than
// accidentally giving a container writable access to a nested mount.
func checkReadOnlySource(path string) error {
	mounts, err := readMountPoints()
	if err != nil {
		return err
	}
	if nested := firstNestedMount(path, mounts); nested != "" {
		return fmt.Errorf("read-only source %s contains nested mount %s; choose a source without nested mounts", path, nested)
	}
	return nil
}

func firstNestedMount(path string, mounts []string) string {
	prefix := strings.TrimSuffix(path, string(os.PathSeparator)) + string(os.PathSeparator)
	for _, mount := range mounts {
		if mount != path && strings.HasPrefix(mount, prefix) {
			return mount
		}
	}
	return ""
}

func unescapeMountField(field string) string {
	for _, pair := range [][2]string{{"\\040", " "}, {"\\011", "\t"}, {"\\012", "\n"}, {"\\134", "\\"}} {
		field = strings.ReplaceAll(field, pair[0], pair[1])
	}
	return field
}

func runStorageCommand(ctx context.Context, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

// growMountedLocked extends a mounted volume's image to size bytes and grows
// its filesystem to match. resize2fs grows a mounted ext4 filesystem through
// the kernel, which journals each step, so stopping at any point (even a
// power cut) leaves a consistent filesystem that a later call finishes
// growing. Growing an unmounted image instead is not crash-safe.
func (manager *volumeManager) growMountedLocked(ctx context.Context, name string, size int64) error {
	image := manager.imagePath(name)
	device, err := loopDevice(manager.mountPath(name), image)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(image, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open volume image: %w", err)
	}
	if err := resizeSparseImage(file, size); err != nil {
		return errors.Join(fmt.Errorf("extend volume image: %w", err), file.Close())
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close grown volume image: %w", err)
	}
	if err := refreshLoopCapacity(device); err != nil {
		return err
	}
	if err := runStorageCommand(ctx, "resize2fs", device); err != nil {
		return fmt.Errorf("grow mounted ext4 filesystem: %w", err)
	}
	return nil
}

// loopDevice returns the loop device mounted at mountPath after checking that
// it is backed by image, so growth can never resize another filesystem.
func loopDevice(mountPath, image string) (string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", fmt.Errorf("read Linux mount table: %w", err)
	}
	device := mountSource(data, mountPath)
	if !strings.HasPrefix(device, "/dev/loop") {
		return "", fmt.Errorf("volume at %s is not mounted from a loop device (source %q)", mountPath, device)
	}
	backing, err := os.ReadFile(filepath.Join("/sys/block", filepath.Base(device), "loop", "backing_file"))
	if err != nil {
		return "", fmt.Errorf("read backing file of %s: %w", device, err)
	}
	expected, err := filepath.EvalSymlinks(image)
	if err != nil {
		return "", fmt.Errorf("resolve volume image path: %w", err)
	}
	if actual := strings.TrimSpace(string(backing)); actual != expected {
		return "", fmt.Errorf("%s is backed by %s, not %s", device, actual, expected)
	}
	return device, nil
}

// mountSource returns the source of the topmost mount at mountPath in a
// /proc/self/mountinfo table, or "" if nothing is mounted there.
func mountSource(mountinfo []byte, mountPath string) string {
	source := ""
	for _, line := range strings.Split(string(mountinfo), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || unescapeMountField(fields[4]) != mountPath {
			continue
		}
		// Optional fields end at "-", followed by type, source and options.
		for index, field := range fields[5:] {
			if field == "-" && 5+index+2 < len(fields) {
				source = unescapeMountField(fields[5+index+2])
				break
			}
		}
	}
	return source
}

// refreshLoopCapacity makes a loop device adopt its backing file's new size.
func refreshLoopCapacity(device string) error {
	file, err := os.Open(device)
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer file.Close()
	if err := unix.IoctlSetInt(int(file.Fd()), unix.LOOP_SET_CAPACITY, 0); err != nil {
		return fmt.Errorf("update capacity of %s: %w", device, err)
	}
	return nil
}

// resizeSparseImage sets a volume image's virtual capacity without allocating
// every host block. ext4 still enforces the image's logical size, while actual
// host disk usage grows as the guest filesystem writes data.
func resizeSparseImage(file *os.File, size int64) error {
	if err := file.Truncate(size); err != nil {
		return err
	}
	return file.Sync()
}

// mountedSource returns the host path for a volume after ensuring the
// filesystem is attached. Host paths are revalidated immediately before use.
func (manager *volumeManager) mountedSource(mount VolumeMount) (string, error) {
	if mount.Type == "host_path" {
		checked, err := resolveMountSources([]VolumeMount{mount})
		if err != nil {
			return "", err
		}
		return checked[0].Source, nil
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if _, exists := manager.volumes[mount.Source]; !exists {
		return "", fmt.Errorf("%w: volume %s not found", errdefs.ErrNotFound, mount.Source)
	}
	if err := manager.ensureMountedLocked(mount.Source); err != nil {
		return "", fmt.Errorf("volume %s is unavailable: %w", mount.Source, err)
	}
	if mount.ReadOnly {
		if err := checkReadOnlySource(manager.path(mount.Source)); err != nil {
			return "", fmt.Errorf("volume %s: %w", mount.Source, err)
		}
	}
	return manager.path(mount.Source), nil
}
