package oci

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// RemapRootVolumes lets a non-root app use volumes from when every app ran as
// root. Root's files appear as the app's own and what the app writes is root's
// on disk, so no owner changes there. supported reports why a volume cannot be
// remapped; those keep an ordinary mount and are named in the error.
func RemapRootVolumes(spec *Spec, supported func(dir string, uids, gids []specs.LinuxIDMapping) error) error {
	user := spec.Process.User
	if user.UID == 0 {
		return nil
	}
	uids, gids := swapWithRoot(user.UID), swapWithRoot(user.GID)
	var errs []error
	for i := range spec.Mounts {
		mount := &spec.Mounts[i]
		if mount.Type != "bind" || filepath.Dir(mount.Source) != PersistVolumeRoot {
			continue
		}
		remap, err := needsRemap(mount.Source, user.UID)
		if err == nil && remap {
			err = supported(mount.Source, uids, gids)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %q: %w", filepath.Base(mount.Source), err))
		} else if remap {
			mount.UIDMappings, mount.GIDMappings = uids, gids
		}
	}
	return errors.Join(errs...)
}

// needsRemap reports whether dir is root's and holds nothing of the app's own.
// The swap would show the app its own files as root's and lock it out of them.
func needsRemap(dir string, uid uint32) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}
	if owner, err := fileOwner(info); err != nil || owner != 0 {
		return false, err
	}
	volume, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer volume.Close()
	for {
		entries, err := volume.Readdir(1024)
		for _, entry := range entries {
			if owner, err := fileOwner(entry); err != nil || owner == uid {
				return false, err
			}
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func fileOwner(info os.FileInfo) (uint32, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("%s: no owner information", info.Name())
	}
	return stat.Uid, nil
}

// swapWithRoot exchanges id and 0 and keeps every other ID. The kernel needs
// each ID at most once on either side.
func swapWithRoot(id uint32) []specs.LinuxIDMapping {
	const ids = math.MaxUint32 // the last value is not an ID
	if id == 0 {
		return []specs.LinuxIDMapping{{Size: ids}}
	}
	mappings := []specs.LinuxIDMapping{{HostID: id, Size: 1}}
	if id > 1 {
		mappings = append(mappings, specs.LinuxIDMapping{ContainerID: 1, HostID: 1, Size: id - 1})
	}
	mappings = append(mappings, specs.LinuxIDMapping{ContainerID: id, Size: 1})
	if next := id + 1; next < ids {
		mappings = append(mappings, specs.LinuxIDMapping{ContainerID: next, HostID: next, Size: ids - next})
	}
	return mappings
}
