package oci

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"

	continuityfs "github.com/containerd/continuity/fs"
	"github.com/moby/sys/user"
)

// maxImageUserFileBytes bounds how much of an image's /etc/passwd or
// /etc/group is read. containerd and moby/sys/user use the same bound.
const maxImageUserFileBytes = 10 << 20

// maxImageUserGroups bounds the supplementary groups an image's /etc/group
// can give its user. Linux lets a process have 65536 (NGROUPS_MAX); the rest
// is room for the primary group and the groups entitlements add. An image
// over the bound could never start, so it is refused when it is deployed.
const maxImageUserGroups = 65536 - 256

// defaultImageUser is used only when the image does not declare a user.
// Authorization is based on the resolved UID, not on the spelling of USER.
func defaultImageUser() User {
	return User{UID: DefaultAppUserID, GID: DefaultAppUserID}
}

// A canonical request for UID and GID zero also works in a scratch image.
func explicitRoot(s string) bool {
	switch s {
	case "root", "0", "root:root", "0:0", "0:root", "root:0":
		return true
	}
	return false
}

// ImageUserNeedsRootfs reports whether resolving userSpec reads the image's
// /etc/passwd or /etc/group. Only a numeric "uid:gid" does not: a name must be
// looked up, and a UID alone takes its primary group from /etc/passwd.
func ImageUserNeedsRootfs(userSpec string) bool {
	if userSpec == "" || explicitRoot(userSpec) {
		return false
	}
	usr, grp, _ := strings.Cut(userSpec, ":")
	return (usr != "" && !isDecimal(usr)) || !isDecimal(grp)
}

func isDecimal(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// ResolveImageUser resolves an image's USER to numeric IDs the way Docker
// does, using moby/sys/user, with unprivileged defaults. The forms
// are user, uid, user:group, uid:gid, user:gid and uid:group; names come from
// /etc/passwd and /etc/group under rootfs. Without a group, the primary group
// is the user's in /etc/passwd (its numeric UID if missing) and the
// supplementary groups are those listing the user in /etc/group. With a group
// there are no supplementary groups. A name the image does not define is an
// error. An empty rootfs resolves numeric IDs only.
//
// The returned AdditionalGids holds the image's supplementary groups alone;
// SetProcessUser builds the process's full group list.
func ResolveImageUser(rootfs, userSpec string) (User, error) {
	if userSpec == "" {
		return defaultImageUser(), nil
	}
	if explicitRoot(userSpec) {
		return User{}, nil
	}
	usr, _, _ := strings.Cut(userSpec, ":")
	if usr == "" {
		return User{}, fmt.Errorf("image USER %q: a user is required before the group", userSpec)
	}
	// A numeric UID without a passwd entry must not inherit the root group.
	defaults := &user.ExecUser{Gid: DefaultAppUserID}
	if uid, err := strconv.ParseUint(usr, 10, 31); err == nil {
		defaults.Gid = int(uid)
	}

	// A missing file stays a nil reader: Docker resolves numeric IDs without one.
	var passwd, group io.Reader
	if rootfs != "" {
		for _, db := range []struct {
			name   string
			reader *io.Reader
		}{{"/etc/passwd", &passwd}, {"/etc/group", &group}} {
			file, err := openImageUserFile(rootfs, db.name)
			if err != nil {
				return User{}, fmt.Errorf("image USER %q: %w", userSpec, err)
			}
			if file != nil {
				defer file.Close()
				*db.reader = io.LimitReader(file, maxImageUserFileBytes)
			}
		}
	}

	resolved, err := user.GetExecUser(userSpec, defaults, passwd, group)
	if err != nil {
		return User{}, fmt.Errorf("image USER %q: %w", userSpec, err)
	}
	// GetExecUser range-checks IDs written in USER, not those read from the files.
	ids := make([]uint32, 0, 2+len(resolved.Sgids))
	seen := make(map[int]bool, len(resolved.Sgids))
	for i, id := range append([]int{resolved.Uid, resolved.Gid}, resolved.Sgids...) {
		if id < 0 || id > math.MaxInt32 {
			return User{}, fmt.Errorf("image USER %q: ID %d in the image's /etc/passwd or /etc/group is out of range", userSpec, id)
		}
		if i >= 2 {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		ids = append(ids, uint32(id))
	}
	if groups := len(ids) - 2; groups > maxImageUserGroups {
		return User{}, fmt.Errorf("image USER %q: the image's /etc/group puts the user in %d groups, more than the %d a process can have", userSpec, groups, maxImageUserGroups)
	}
	return User{UID: ids[0], GID: ids[1], AdditionalGids: ids[2:]}, nil
}

// openImageUserFile opens /etc/passwd or /etc/group of an untrusted image.
// Symlinks resolve inside rootfs, never out to the host. Only a regular file
// of bounded size is opened: the agent reads it as host root, where opening a
// FIFO blocks and opening a device node acts on that device. A file the image
// does not have returns nil.
func openImageUserFile(rootfs, name string) (*os.File, error) {
	hostPath, err := continuityfs.RootPath(rootfs, name)
	if err != nil {
		return nil, fmt.Errorf("resolving %s in the image: %w", name, err)
	}
	info, err := os.Lstat(hostPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s in the image: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s in the image is not a regular file", name)
	}
	if info.Size() > maxImageUserFileBytes {
		return nil, fmt.Errorf("%s in the image is larger than %d bytes", name, maxImageUserFileBytes)
	}
	file, err := os.OpenFile(hostPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("reading %s in the image: %w", name, err)
	}
	// The path was checked before it was opened; confirm the open file is that one.
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		file.Close()
		return nil, fmt.Errorf("%s in the image changed while it was read", name)
	}
	return file, nil
}

// SetProcessUser runs the container process as user. Its supplementary groups
// are the user's primary group and image groups, as Docker and containerd set
// them, followed by the groups entitlements have added for device and socket
// access. Entitlements applied later keep appending to the same list.
func SetProcessUser(spec *Spec, user User) {
	added := spec.Process.User.AdditionalGids
	groups := make([]uint32, 0, 1+len(user.AdditionalGids)+len(added))
	seen := make(map[uint32]bool, cap(groups))
	for _, list := range [][]uint32{{user.GID}, user.AdditionalGids, added} {
		for _, gid := range list {
			if !seen[gid] {
				seen[gid] = true
				groups = append(groups, gid)
			}
		}
	}
	spec.Process.User = User{UID: user.UID, GID: user.GID, AdditionalGids: groups}
}
