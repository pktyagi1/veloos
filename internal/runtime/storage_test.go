package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/containerd/errdefs"
)

func TestValidateVolume(t *testing.T) {
	tests := []struct {
		name    string
		spec    VolumeSpec
		wantErr bool
	}{
		{name: "minimum size", spec: VolumeSpec{Name: "database", SizeMiB: minVolumeMiB}},
		{name: "maximum size", spec: VolumeSpec{Name: "archive", SizeMiB: maxVolumeMiB}},
		{name: "uppercase name", spec: VolumeSpec{Name: "Data", SizeMiB: 64}, wantErr: true},
		{name: "too small", spec: VolumeSpec{Name: "data", SizeMiB: minVolumeMiB - 1}, wantErr: true},
		{name: "too large", spec: VolumeSpec{Name: "data", SizeMiB: maxVolumeMiB + 1}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateVolume(test.spec)
			if (err != nil) != test.wantErr {
				t.Fatalf("ValidateVolume(%+v) error=%v, wantErr=%t", test.spec, err, test.wantErr)
			}
		})
	}
}

// TestSparseVolumeImage checks that virtual capacity does not reserve the same
// amount of physical space on the host.
func TestSparseVolumeImage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "volume.ext4")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	const size = 128 * 1024 * 1024
	if err := resizeSparseImage(file, size); err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if info.Size() != size {
		t.Fatalf("logical size=%d, want %d", info.Size(), size)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("file stat does not expose allocated blocks")
	}
	allocatedBytes := stat.Blocks * 512
	if allocatedBytes >= size/4 {
		t.Fatalf("sparse image allocated %d bytes for %d bytes of virtual capacity", allocatedBytes, size)
	}
}

func TestValidateMountDefinitions(t *testing.T) {
	tests := []struct {
		name    string
		mounts  []VolumeMount
		wantErr bool
	}{
		{name: "managed volume", mounts: []VolumeMount{{Type: "volume", Source: "database", Target: "/var/lib/app"}}},
		{name: "host directory", mounts: []VolumeMount{{Type: "host_path", Source: "/srv/app-data", Target: "/data"}}},
		{name: "relative host path", mounts: []VolumeMount{{Type: "host_path", Source: "app-data", Target: "/data"}}, wantErr: true},
		{name: "container root", mounts: []VolumeMount{{Type: "volume", Source: "data", Target: "/"}}, wantErr: true},
		{name: "unclean target", mounts: []VolumeMount{{Type: "volume", Source: "data", Target: "/var/../etc"}}, wantErr: true},
		{name: "overlapping targets", mounts: []VolumeMount{
			{Type: "volume", Source: "one", Target: "/data"},
			{Type: "volume", Source: "two", Target: "/data/db"},
		}, wantErr: true},
		{name: "unknown type", mounts: []VolumeMount{{Type: "device", Source: "/dev/sda", Target: "/disk"}}, wantErr: true},
		{name: "private SELinux policy", mounts: []VolumeMount{{Type: "host_path", Source: "/srv/data", Target: "/data", SELinux: SELinuxPrivate}}},
		{name: "shared SELinux policy", mounts: []VolumeMount{{Type: "volume", Source: "database", Target: "/data", SELinux: SELinuxShared}}},
		{name: "unknown SELinux policy", mounts: []VolumeMount{{Type: "volume", Source: "database", Target: "/data", SELinux: "automatic"}}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateMountDefinitions(test.mounts)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateMountDefinitions(%+v) error=%v, wantErr=%t", test.mounts, err, test.wantErr)
			}
		})
	}
}

func TestVolumeMountJSONReadOnlyDefaults(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantRead bool
	}{
		{name: "host folder defaults to read-only", input: `{"type":"host_path","source":"/srv/data","target":"/data"}`, wantRead: true},
		{name: "host folder can be explicitly writable", input: `{"type":"host_path","source":"/srv/data","target":"/data","read_only":false}`},
		{name: "managed volume defaults to writable", input: `{"type":"volume","source":"database","target":"/data"}`},
		{name: "managed volume can be explicitly read-only", input: `{"type":"volume","source":"database","target":"/data","read_only":true}`, wantRead: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var mount VolumeMount
			if err := json.Unmarshal([]byte(test.input), &mount); err != nil {
				t.Fatal(err)
			}
			if mount.ReadOnly != test.wantRead {
				t.Fatalf("read_only=%t, want %t", mount.ReadOnly, test.wantRead)
			}
		})
	}
	var mount VolumeMount
	if err := json.Unmarshal([]byte(`{"type":"host_path","source":"/srv/data","target":"/data","read_onyl":false}`), &mount); err == nil {
		t.Fatal("unknown storage-mapping field was accepted")
	}
	if err := json.Unmarshal([]byte(`{"type":"host_path","source":"/srv/data","target":"/data","selinux":"private"}`), &mount); err != nil || mount.SELinux != SELinuxPrivate {
		t.Fatalf("SELinux policy=%q error=%v", mount.SELinux, err)
	}
	if err := json.Unmarshal([]byte(`{"type":"host_path","source":"/srv/data","target":"/data","selinux":"invalid"}`), &mount); err != nil {
		t.Fatal(err)
	}
	request := validRequest()
	request.Mounts = []VolumeMount{mount}
	if err := ValidateCreate(request); err == nil {
		t.Fatal("unknown SELinux policy was accepted")
	}
}

func TestResolveHostMountSource(t *testing.T) {
	directory := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveMountSources([]VolumeMount{{Type: "host_path", Source: link, Target: "/data"}})
	if err != nil {
		t.Fatal(err)
	}
	if resolved[0].Source != directory {
		t.Fatalf("host path=%q, want resolved path %q", resolved[0].Source, directory)
	}
}

func TestStoredHostMountRejectsRedirectedFolder(t *testing.T) {
	root := t.TempDir()
	original := filepath.Join(root, "original")
	replacement := filepath.Join(root, "replacement")
	for _, directory := range []string{original, replacement} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	engine := &Containerd{}
	stored, err := engine.validateStorageMounts([]VolumeMount{{Type: "host_path", Source: original, Target: "/data"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.validateStoredStorageMounts(stored); err != nil {
		t.Fatalf("unchanged folder rejected: %v", err)
	}
	if err := os.Rename(original, filepath.Join(root, "old-folder")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, original); err != nil {
		t.Fatal(err)
	}
	if err := engine.validateStoredStorageMounts(stored); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("redirected folder error=%v, want failed-precondition", err)
	}
}

func TestProtectedHostPaths(t *testing.T) {
	for _, path := range []string{"/", "/proc", "/proc/1/root", "/sys", "/dev", "/run/secrets"} {
		if !isProtectedHostPath(path) {
			t.Errorf("isProtectedHostPath(%q)=false", path)
		}
	}
	for _, path := range []string{"/home/user/data", "/srv/containers"} {
		if isProtectedHostPath(path) {
			t.Errorf("isProtectedHostPath(%q)=true", path)
		}
	}
}

func TestNestedReadOnlyMountDetection(t *testing.T) {
	mounts := parseMountPoints([]byte(
		"1 0 0:1 / /srv/data rw - ext4 /dev/loop0 rw\n" +
			"2 1 0:2 / /srv/data/nested\\040folder rw - tmpfs tmpfs rw\n" +
			"3 0 0:3 / /srv/database rw - tmpfs tmpfs rw\n",
	))
	if got := firstNestedMount("/srv/data", mounts); got != "/srv/data/nested folder" {
		t.Fatalf("nested mount=%q", got)
	}
	if got := firstNestedMount("/srv/data/nested folder", mounts); got != "" {
		t.Fatalf("a source's own mount should be allowed, got %q", got)
	}
	if got := firstNestedMount("/srv/dat", mounts); got != "" {
		t.Fatalf("matched a sibling path as a nested mount: %q", got)
	}
}

func TestVolumeManagerInitializesEmptyStorage(t *testing.T) {
	manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
	if err != nil {
		t.Fatal(err)
	}
	volumes, err := manager.list()
	if err != nil {
		t.Fatal(err)
	}
	if len(volumes) != 0 {
		t.Fatalf("new storage has %d volumes, want 0", len(volumes))
	}
}

func TestVolumeDeleteKeepsImageWhenMetadataCannotBeSaved(t *testing.T) {
	root := t.TempDir()
	images := filepath.Join(root, "images")
	mounts := filepath.Join(root, "mounts")
	if err := os.MkdirAll(images, 0o700); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(images, "database.ext4")
	if err := os.WriteFile(image, []byte("volume image"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := VolumeSpec{Name: "database", SizeMiB: minVolumeMiB}
	records := filepath.Join(root, "volumes.json")
	manager := &volumeManager{
		images: images, mounts: mounts,
		records: records,
		volumes: map[string]VolumeSpec{spec.Name: spec},
	}
	if err := manager.saveLocked(); err != nil {
		t.Fatal(err)
	}
	manager.records = filepath.Join(root, "missing", "volumes.json")

	if err := manager.delete(context.Background(), spec.Name); err == nil {
		t.Fatal("delete succeeded even though metadata could not be saved")
	}
	if got, exists := manager.volumes[spec.Name]; !exists || got != spec {
		t.Fatalf("volume metadata after failed delete=%+v, exists=%t", got, exists)
	}
	if _, err := os.Stat(image); err != nil {
		t.Fatalf("volume image was removed despite metadata failure: %v", err)
	}
	data, err := os.ReadFile(records)
	if err != nil {
		t.Fatal(err)
	}
	var saved []volumeRecord
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 1 || saved[0].VolumeSpec != spec || saved[0].Deleting {
		t.Fatalf("saved metadata after failed deletion=%s error=%v", data, err)
	}
}

// One volume whose interrupted growth cannot be finished must not keep velod
// down: startup reports it and keeps it offline as recovery-required.
func TestUnrecoverableGrowthDoesNotStopStartup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "storage")
	if err := os.MkdirAll(filepath.Join(root, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	spec := VolumeSpec{Name: "damaged", SizeMiB: 32}
	records, err := json.Marshal([]volumeRecord{{VolumeSpec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "volumes.json"), records, 0o600); err != nil {
		t.Fatal(err)
	}
	// Larger than recorded, so growth was interrupted, but with no filesystem
	// in it, so it cannot be mounted to finish the growth.
	image := filepath.Join(root, "images", "damaged.ext4")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, 64*1024*1024); err != nil {
		t.Fatal(err)
	}
	manager, err := newVolumeManager(root)
	if err != nil {
		t.Fatalf("one unrecoverable volume stopped startup: %v", err)
	}
	if len(manager.recoveryProblems) != 1 || !strings.Contains(manager.recoveryProblems[0].Error(), "volume damaged") {
		t.Fatalf("recovery problems=%v", manager.recoveryProblems)
	}
	volumes, err := manager.list()
	if err != nil || len(volumes) != 1 || volumes[0].Status != "recovery-required" || volumes[0].SizeMiB != 32 {
		t.Fatalf("volumes=%+v error=%v", volumes, err)
	}
	if err := manager.ensureMountedLocked(spec.Name); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("an unrecovered volume could be attached: %v", err)
	}
	if err := manager.resize(context.Background(), spec.Name, 64); err == nil || !strings.Contains(err.Error(), "recover previous growth") {
		t.Fatalf("resize of an unrecoverable volume returned %v", err)
	}
}

func TestMountSource(t *testing.T) {
	table := []byte(`22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
98 22 7:0 / /var/lib/veloos/storage/mounts/data rw,nosuid,nodev,relatime shared:50 - ext4 /dev/loop0 rw
99 22 7:1 / /var/lib/veloos/storage/mounts/old\040data rw,nosuid,nodev - ext4 /dev/loop1 rw
100 98 0:52 / /var/lib/veloos/storage/mounts/data rw - tmpfs tmpfs rw
`)
	for mountPath, want := range map[string]string{
		"/var/lib/veloos/storage/mounts/old data": "/dev/loop1",
		// Growth must not pick a loop device hidden under another mount.
		"/var/lib/veloos/storage/mounts/data":  "tmpfs",
		"/var/lib/veloos/storage/mounts/other": "",
	} {
		if got := mountSource(table, mountPath); got != want {
			t.Errorf("mountSource(%s)=%q, want %q", mountPath, got, want)
		}
	}
}

func TestPendingVolumeDeletionCanBeRetried(t *testing.T) {
	manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
	if err != nil {
		t.Fatal(err)
	}
	spec := VolumeSpec{Name: "data", SizeMiB: 32}
	manager.volumes[spec.Name] = spec
	image := manager.imagePath(spec.Name)
	if err := os.Mkdir(image, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(image, "test-data")
	if err := os.WriteFile(marker, []byte("preserve until deletion can finish"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.saveLocked(); err != nil {
		t.Fatal(err)
	}
	if err := manager.delete(context.Background(), spec.Name); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("unfinished deletion returned %v", err)
	}
	data, err := os.ReadFile(manager.records)
	if err != nil {
		t.Fatal(err)
	}
	var saved []volumeRecord
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 1 || saved[0].VolumeSpec != spec || !saved[0].Deleting {
		t.Fatalf("deletion intent was not persisted: metadata=%s error=%v", data, err)
	}
	volumes, err := manager.list()
	if err != nil || len(volumes) != 1 || volumes[0].Status != "deletion-pending" ||
		volumes[0].UsedBytes != nil || volumes[0].AvailableBytes != nil {
		t.Fatalf("pending deletion inventory=%+v error=%v", volumes, err)
	}
	if err := manager.resize(context.Background(), spec.Name, 64); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("pending deletion was allowed to grow: %v", err)
	}
	if _, err := manager.mountedSource(VolumeMount{Type: "volume", Source: spec.Name, Target: "/data"}); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("pending deletion was allowed to mount: %v", err)
	}
	if _, err := newVolumeManager(manager.root); err == nil {
		t.Fatal("restart ignored the unfinished deletion")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("data disappeared before deletion could finish: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := manager.delete(context.Background(), spec.Name); err != nil {
		t.Fatalf("retry deletion: %v", err)
	}
	volumes, err = manager.list()
	if err != nil || len(volumes) != 0 {
		t.Fatalf("inventory after deletion retry=%+v error=%v", volumes, err)
	}
}

func TestInterruptedVolumeDeletionCompletesOnRestart(t *testing.T) {
	for _, stage := range []string{"image remains", "image already removed", "final metadata save failed"} {
		t.Run(stage, func(t *testing.T) {
			manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
			if err != nil {
				t.Fatal(err)
			}
			spec := VolumeSpec{Name: "data", SizeMiB: 32}
			manager.volumes[spec.Name] = spec
			image := manager.imagePath(spec.Name)
			if err := os.WriteFile(image, []byte("test image"), 0o600); err != nil {
				t.Fatal(err)
			}
			manager.markDeleting(spec.Name)
			if err := manager.saveLocked(); err != nil {
				t.Fatal(err)
			}
			switch stage {
			case "image already removed":
				if err := os.Remove(image); err != nil {
					t.Fatal(err)
				}
			case "final metadata save failed":
				manager.records = filepath.Join(manager.root, "missing", "volumes.json")
				if err := manager.finishVolumeDeletion(context.Background(), spec.Name); err == nil || !manager.deleting[spec.Name] {
					t.Fatalf("final metadata failure was not retained: %v", err)
				}
			}

			restarted, err := newVolumeManager(manager.root)
			if err != nil {
				t.Fatalf("resume deletion: %v", err)
			}
			if _, err := os.Stat(image); !os.IsNotExist(err) {
				t.Fatalf("deleted image still exists: %v", err)
			}
			volumes, err := restarted.list()
			if err != nil || len(volumes) != 0 {
				t.Fatalf("inventory after recovered deletion=%+v error=%v", volumes, err)
			}
			again, err := newVolumeManager(manager.root)
			if err != nil || len(again.volumes) != 0 {
				t.Fatalf("recovered deletion was not persisted: manager=%+v error=%v", again, err)
			}
		})
	}
}

func TestInterruptedVolumeCreationIsRecovered(t *testing.T) {
	for _, stage := range []string{"marker only", "image created", "volume recorded"} {
		t.Run(stage, func(t *testing.T) {
			manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
			if err != nil {
				t.Fatal(err)
			}
			spec := VolumeSpec{Name: "data", SizeMiB: 32}
			image := manager.imagePath(spec.Name)
			if err := manager.markCreating(spec.Name); err != nil {
				t.Fatal(err)
			}
			if stage != "marker only" {
				if err := os.WriteFile(image, []byte("test image"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(manager.mountPath(spec.Name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "volume recorded" {
				manager.volumes[spec.Name] = spec
				if err := manager.saveLocked(); err != nil {
					t.Fatal(err)
				}
				// No real filesystem: skip mounting during the restart.
				if err := manager.recoverInterruptedCreations(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(image); err != nil {
					t.Fatalf("recorded volume image was removed: %v", err)
				}
			} else {
				if _, err := newVolumeManager(manager.root); err != nil {
					t.Fatalf("recover interrupted creation: %v", err)
				}
				for _, leftover := range []string{image, manager.mountPath(spec.Name)} {
					if _, err := os.Stat(leftover); !os.IsNotExist(err) {
						t.Fatalf("%s was not removed: %v", leftover, err)
					}
				}
			}
			if _, err := os.Stat(manager.creatingPath(spec.Name)); !os.IsNotExist(err) {
				t.Fatalf("creation marker was not removed: %v", err)
			}
		})
	}

	// An image without a marker was not made by an interrupted create, so it
	// is reported and kept.
	manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
	if err != nil {
		t.Fatal(err)
	}
	image := manager.imagePath("data")
	if err := os.WriteFile(image, []byte("someone's data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newVolumeManager(manager.root); err != nil {
		t.Fatal(err)
	}
	err = manager.create(context.Background(), VolumeSpec{Name: "data", SizeMiB: 32})
	if !errors.Is(err, errdefs.ErrAlreadyExists) {
		t.Fatalf("create over an unknown image: %v", err)
	}
	if data, readErr := os.ReadFile(image); readErr != nil || string(data) != "someone's data" {
		t.Fatalf("unknown image changed: %q %v", data, readErr)
	}
	if _, err := os.Stat(manager.creatingPath("data")); !os.IsNotExist(err) {
		t.Fatalf("refused create left a marker: %v", err)
	}
}

func TestContainerMountsBuildsSafeBindOptions(t *testing.T) {
	engine := &Containerd{volumes: &volumeManager{mounts: "/var/lib/veloos/storage/mounts"}}
	mounts := engine.containerMounts("web", []VolumeMount{
		{Type: "volume", Source: "database", Target: "/var/lib/database"},
		{Type: "host_path", Source: "/srv/config", Target: "/etc/app", ReadOnly: true},
	})
	if len(mounts) != 4 {
		t.Fatalf("got %d mounts, want 2 generated and 2 storage mounts", len(mounts))
	}
	if mounts[2].Source != "/var/lib/veloos/storage/mounts/database" ||
		mounts[2].Destination != "/var/lib/database" ||
		!reflect.DeepEqual(mounts[2].Options, []string{"rbind", "nosuid", "nodev", "rw"}) {
		t.Fatalf("managed volume mount=%+v", mounts[2])
	}
	if mounts[3].Source != "/srv/config" || mounts[3].Destination != "/etc/app" ||
		!reflect.DeepEqual(mounts[3].Options, []string{"rbind", "nosuid", "nodev", "ro"}) {
		t.Fatalf("read-only host mount=%+v", mounts[3])
	}
}

// TestLiveManagedVolumeStorage runs only when explicitly requested as root.
// It verifies the actual ext4/loop-device path, not just the metadata helpers.
func TestLiveManagedVolumeStorage(t *testing.T) {
	if os.Getenv("VELOOS_TEST_STORAGE") != "1" {
		t.Skip("set VELOOS_TEST_STORAGE=1 to exercise real loop-mounted filesystems")
	}
	if os.Geteuid() != 0 {
		t.Fatal("live storage test requires root")
	}
	manager, err := newVolumeManager(filepath.Join(t.TempDir(), "storage"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spec := VolumeSpec{Name: "persist", SizeMiB: minVolumeMiB}
	if err := manager.create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.delete(ctx, spec.Name); err != nil {
			t.Errorf("clean up live volume: %v", err)
		}
	})
	imageInfo, err := os.Stat(manager.imagePath(spec.Name))
	if err != nil {
		t.Fatal(err)
	}
	imageStat, ok := imageInfo.Sys().(*syscall.Stat_t)
	if !ok || imageStat.Blocks*512 >= imageInfo.Size() {
		t.Fatalf("new volume did not remain sparse: size=%d stat=%v", imageInfo.Size(), imageInfo.Sys())
	}

	marker := filepath.Join(manager.path(spec.Name), "marker.txt")
	if err := os.WriteFile(marker, []byte("volume data survives growth\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(manager.path(spec.Name), 0o750); err != nil {
		t.Fatal(err)
	}
	before, err := manager.list()
	if err != nil || len(before) != 1 {
		t.Fatalf("list created volume=%+v error=%v", before, err)
	}
	if before[0].UsedBytes == nil || before[0].AvailableBytes == nil ||
		*before[0].AvailableBytes > uint64(minVolumeMiB)*1024*1024 {
		t.Fatalf("filesystem available bytes exceed hard capacity: %+v", before[0])
	}
	if err := manager.resize(ctx, spec.Name, minVolumeMiB*2); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "volume data survives growth\n" {
		t.Fatalf("data after growth=%q error=%v", data, err)
	}
	info, err := os.Stat(manager.path(spec.Name))
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("volume root permissions after growth: info=%v error=%v", info, err)
	}
	after, err := manager.list()
	if err != nil || after[0].SizeMiB != minVolumeMiB*2 {
		t.Fatalf("volume after growth=%+v error=%v", after, err)
	}
	imageInfo, err = os.Stat(manager.imagePath(spec.Name))
	if err != nil {
		t.Fatal(err)
	}
	if imageInfo.Size() != int64(minVolumeMiB*2)*1024*1024 {
		t.Fatalf("grown image logical size=%d", imageInfo.Size())
	}
}

// TestLiveInterruptedVolumeGrowth recreates what a crash during growth leaves
// behind: an image larger than its record, with the mounted filesystem partly
// grown or not grown at all. Each new volume manager is a velod restart and
// must finish the growth with the data intact and the filesystem clean.
func TestLiveInterruptedVolumeGrowth(t *testing.T) {
	if os.Getenv("VELOOS_TEST_STORAGE") != "1" {
		t.Skip("set VELOOS_TEST_STORAGE=1 to exercise real loop-mounted filesystems")
	}
	if os.Geteuid() != 0 {
		t.Fatal("live storage test requires root")
	}
	const mib = 1024 * 1024
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "storage")
	manager, err := newVolumeManager(root)
	if err != nil {
		t.Fatal(err)
	}
	spec := VolumeSpec{Name: "grow", SizeMiB: minVolumeMiB}
	if err := manager.create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.delete(ctx, spec.Name); err != nil {
			t.Errorf("clean up live volume: %v", err)
		}
	})
	image := manager.imagePath(spec.Name)
	mountPath := manager.mountPath(spec.Name)
	marker := filepath.Join(mountPath, "marker")
	if err := os.WriteFile(marker, []byte("kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		output, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, output)
		}
		return string(output)
	}
	filesystemMiB := func() int64 {
		t.Helper()
		device, err := loopDevice(mountPath, image)
		if err != nil {
			t.Fatal(err)
		}
		var blocks, blockSize int64
		for _, line := range strings.Split(run("dumpe2fs", "-h", device), "\n") {
			if value, found := strings.CutPrefix(line, "Block count:"); found {
				blocks, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			}
			if value, found := strings.CutPrefix(line, "Block size:"); found {
				blockSize, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			}
		}
		return blocks * blockSize / mib
	}
	restart := func(wantMiB int) {
		t.Helper()
		var err error
		if manager, err = newVolumeManager(root); err != nil {
			t.Fatalf("restart: %v", err)
		}
		if len(manager.recoveryProblems) != 0 {
			t.Fatalf("recovery problems: %v", manager.recoveryProblems)
		}
		volumes, err := manager.list()
		if err != nil || len(volumes) != 1 || volumes[0].Status != "ready" || volumes[0].SizeMiB != wantMiB {
			t.Fatalf("volumes after restart=%+v error=%v", volumes, err)
		}
		if got := filesystemMiB(); got != int64(wantMiB) {
			t.Fatalf("filesystem is %d MiB after restart, want %d", got, wantMiB)
		}
	}

	// velod stopped partway through growth; the volume stays mounted.
	if err := os.Truncate(image, 64*mib); err != nil {
		t.Fatal(err)
	}
	device, err := loopDevice(mountPath, image)
	if err != nil {
		t.Fatal(err)
	}
	if err := refreshLoopCapacity(device); err != nil {
		t.Fatal(err)
	}
	run("resize2fs", device, "48M")
	restart(64)

	// The host lost power after the image was extended: nothing is mounted.
	run("umount", mountPath)
	if err := os.Truncate(image, 96*mib); err != nil {
		t.Fatal(err)
	}
	restart(96)

	// Saving the recovered size fails: the volume stays recovery-required and
	// unattachable, and a later resize finishes the recovery.
	if err := os.Truncate(image, 128*mib); err != nil {
		t.Fatal(err)
	}
	blocker := manager.records + ".tmp"
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if manager, err = newVolumeManager(root); err != nil {
		t.Fatalf("a failed recovery stopped startup: %v", err)
	}
	if len(manager.recoveryProblems) != 1 {
		t.Fatalf("recovery problems: %v", manager.recoveryProblems)
	}
	volumes, err := manager.list()
	if err != nil || len(volumes) != 1 || volumes[0].Status != "recovery-required" || volumes[0].SizeMiB != 96 {
		t.Fatalf("volumes after failed recovery=%+v error=%v", volumes, err)
	}
	if err := manager.ensureMountedLocked(spec.Name); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("a volume needing recovery could be attached: %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := manager.resize(ctx, spec.Name, 128); err != nil {
		t.Fatalf("resize to finish recovery: %v", err)
	}
	if volumes, err := manager.list(); err != nil || volumes[0].Status != "ready" || volumes[0].SizeMiB != 128 || filesystemMiB() != 128 {
		t.Fatalf("volumes after recovery=%+v error=%v", volumes, err)
	}

	if data, err := os.ReadFile(marker); err != nil || string(data) != "kept\n" {
		t.Fatalf("data after recovered growth=%q error=%v", data, err)
	}
	run("umount", mountPath)
	run("e2fsck", "-f", "-n", image)
}
