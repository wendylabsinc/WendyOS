package oci

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// PersistVolumeRoot holds volumes shared by name across applications.
var PersistVolumeRoot = "/var/lib/wendy/volumes"

// PreparePersistVolumes gives a newly created directory to its first writer.
// The existing contents and owner of a named volume are independent of any
// particular deployment. Never walk, chmod or chown an existing volume.
func PreparePersistVolumes(spec *Spec, validateOnly bool) error {
	for _, mount := range spec.Mounts {
		if mount.Type != "bind" || filepath.Dir(mount.Source) != PersistVolumeRoot {
			continue
		}
		owner := spec.Process.User
		if owner.UID == 0 {
			if spec.Linux == nil || len(spec.Linux.UIDMappings) != 1 || len(spec.Linux.GIDMappings) != 1 ||
				spec.Linux.UIDMappings[0].HostID == 0 || owner.GID >= spec.Linux.GIDMappings[0].Size {
				return fmt.Errorf("persist volume %q requires a mapped app owner", filepath.Base(mount.Source))
			}
			owner.UID = spec.Linux.UIDMappings[0].HostID
			owner.GID += spec.Linux.GIDMappings[0].HostID
		}
		if err := prepareVolume(mount.Source, owner, validateOnly); err != nil {
			return fmt.Errorf("preparing persist volume %q: %w", filepath.Base(mount.Source), err)
		}
	}
	return nil
}

func prepareVolume(dir string, user User, validateOnly bool) error {
	if !validateOnly {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return err
		}
		// Exclusive mkdir determines ownership even for concurrent deployments.
		if err := os.Mkdir(dir, 0o755); err == nil {
			if err := os.Lchown(dir, int(user.UID), int(user.GID)); err != nil {
				_ = os.Remove(dir) // only removes an empty directory
				return fmt.Errorf("setting initial owner %d:%d: %w", user.UID, user.GID, err)
			}
			return nil
		} else if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if validateOnly && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a directory, found %s", info.Mode().Type())
	}
	return nil
}
