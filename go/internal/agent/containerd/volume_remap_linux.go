package containerd

import (
	"fmt"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

// checkRemappedMount applies the mapping to a detached copy of the mount at
// dir. Support depends on both the kernel and the filesystem.
func checkRemappedMount(dir string, uids, gids []specs.LinuxIDMapping) error {
	userns, err := mount.GetUsernsFD(formatIDMappings(uids), formatIDMappings(gids))
	if err != nil {
		return fmt.Errorf("preparing the ID mapping: %w", err)
	}
	defer userns.Close()
	tree, err := unix.OpenTree(unix.AT_FDCWD, dir, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		return fmt.Errorf("copying the mount: %w", err)
	}
	defer unix.Close(tree)
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, &unix.MountAttr{
		Attr_set: unix.MOUNT_ATTR_IDMAP, Userns_fd: uint64(userns.Fd()),
	}); err != nil {
		return fmt.Errorf("the kernel or filesystem does not support ID-mapped mounts: %w", err)
	}
	return nil
}

func formatIDMappings(mappings []specs.LinuxIDMapping) string {
	parts := make([]string, len(mappings))
	for i, m := range mappings {
		parts[i] = fmt.Sprintf("%d:%d:%d", m.ContainerID, m.HostID, m.Size)
	}
	return strings.Join(parts, ",")
}
