package oci

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func volumeSpec(t *testing.T, root, name string, user User) *Spec {
	t.Helper()
	old := PersistVolumeRoot
	PersistVolumeRoot = root
	t.Cleanup(func() { PersistVolumeRoot = old })
	spec := DefaultSpec("rootfs", nil)
	spec.Process.User = user
	spec.Mounts = append(spec.Mounts, Mount{Destination: "/data", Source: filepath.Join(root, name), Type: "bind"})
	return spec
}

func supportsRemap(string, []specs.LinuxIDMapping, []specs.LinuxIDMapping) error { return nil }

// view returns the owner an app sees for an owner on disk.
func view(t *testing.T, mappings []specs.LinuxIDMapping, disk uint32) uint32 {
	t.Helper()
	for _, m := range mappings {
		if disk >= m.ContainerID && disk-m.ContainerID < m.Size {
			return m.HostID + disk - m.ContainerID
		}
	}
	t.Fatalf("ID %d on disk has no mapping in %v", disk, mappings)
	return 0
}

// /usr belongs to root everywhere, so it stands in for an old volume.
func TestRemapRootVolumes(t *testing.T) {
	const lastID = math.MaxUint32 - 1
	for _, user := range []User{{UID: 65532, GID: 65532}, {UID: 1, GID: 27}, {UID: 1000, GID: 0}, {UID: lastID, GID: lastID}} {
		spec := volumeSpec(t, "/", "usr", user)
		if err := RemapRootVolumes(spec, supportsRemap); err != nil {
			t.Fatal(err)
		}
		mount := spec.Mounts[len(spec.Mounts)-1]
		if got := view(t, mount.UIDMappings, 0); got != user.UID {
			t.Errorf("%d:%d sees root's files as user %d", user.UID, user.GID, got)
		}
		if got := view(t, mount.GIDMappings, 0); got != user.GID {
			t.Errorf("%d:%d sees root's files as group %d", user.UID, user.GID, got)
		}
		if got := view(t, mount.UIDMappings, 999); got != 999 {
			t.Errorf("%d:%d sees user 999's files as user %d", user.UID, user.GID, got)
		}
		// The kernel refuses a mapping that covers an ID twice.
		for _, mappings := range [][]specs.LinuxIDMapping{mount.UIDMappings, mount.GIDMappings} {
			var total uint64
			for _, m := range mappings {
				if m.Size == 0 {
					t.Errorf("%d:%d has an empty mapping: %v", user.UID, user.GID, mappings)
				}
				total += uint64(m.Size)
			}
			if total != math.MaxUint32 {
				t.Errorf("%d:%d maps %d IDs, want every ID once: %v", user.UID, user.GID, total, mappings)
			}
		}
		for _, other := range spec.Mounts[:len(spec.Mounts)-1] {
			if other.UIDMappings != nil || other.GIDMappings != nil {
				t.Errorf("remapped %s, which is not a volume", other.Destination)
			}
		}
	}
}

func TestRemapRootVolumesLeavesOthersAlone(t *testing.T) {
	own := t.TempDir()
	dir := filepath.Join(own, "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(dir, 1000, 1000); err != nil {
			t.Fatal(err)
		}
	}
	other := volumeSpec(t, own, "data", User{UID: 65532, GID: 65532})
	if err := RemapRootVolumes(other, supportsRemap); err != nil {
		t.Fatal(err)
	}
	if other.Mounts[len(other.Mounts)-1].UIDMappings != nil {
		t.Error("remapped a volume that belongs to another user")
	}
	root := volumeSpec(t, "/", "usr", User{})
	if err := RemapRootVolumes(root, supportsRemap); err != nil {
		t.Fatal(err)
	}
	if root.Mounts[len(root.Mounts)-1].UIDMappings != nil {
		t.Error("remapped a volume for a container-root app")
	}
}

func TestRemapRootVolumesWithoutSupport(t *testing.T) {
	spec := volumeSpec(t, "/", "usr", User{UID: 65532, GID: 65532})
	err := RemapRootVolumes(spec, func(string, []specs.LinuxIDMapping, []specs.LinuxIDMapping) error {
		return errors.New("kernel too old")
	})
	if err == nil || !strings.Contains(err.Error(), "usr") || !strings.Contains(err.Error(), "kernel too old") {
		t.Errorf("err = %v, want the volume and the reason", err)
	}
	if mount := spec.Mounts[len(spec.Mounts)-1]; mount.UIDMappings != nil || mount.GIDMappings != nil {
		t.Error("kept a mapping that would stop the app from starting")
	}
}
