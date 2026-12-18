package oci

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// PersistVolumeRoot is the host directory that holds persistent volumes, one
// subdirectory per volume name. Tests redirect it to a temporary directory.
var PersistVolumeRoot = "/var/lib/wendy/volumes"

// maxVolumeDepth bounds how deep ChownVolume follows directories, because it
// holds each level open while it works below it. No real volume nests this
// deep; one that does keeps its owner and is reported.
const maxVolumeDepth = 1024

// PersistVolumes returns the host directories of the persistent volumes that
// spec mounts.
func PersistVolumes(spec *Spec) []string {
	var dirs []string
	for _, m := range spec.Mounts {
		if m.Type == "bind" && filepath.Dir(m.Source) == PersistVolumeRoot {
			dirs = appendUnique(dirs, m.Source)
		}
	}
	return dirs
}

// ChownVolume gives the persistent volume at dir to a non-root container user
// (WDY-4448). The agent creates a volume as root, and an app that ran as root
// filled it with root's files; the user the image declares expects to own its
// data, and can only write it without CAP_DAC_OVERRIDE if it does.
//
// The rule follows Kubernetes' fsGroupChangePolicy OnRootMismatch: when the
// volume's top directory is not owned by uid, everything in the volume is
// given to uid:gid; when it already is, nothing is read or changed. A root
// user changes nothing. changed reports whether ownership was changed.
//
// The top directory changes last and only when every entry below it changed,
// so a pass that failed or was interrupted runs again on the next deploy.
func ChownVolume(dir string, uid, gid uint32) (changed bool, err error) {
	return chownVolume(dir, uid, gid, (*os.Root).Lchown)
}

// chownVolume is ChownVolume with the ownership change injected, so the rule
// and the walk can be tested without the privilege to change owners.
//
// The volume's content is written by apps and is not trusted. Each directory
// is opened as an os.Root inside its parent and its entries are changed by
// name within it, without following symlinks, so the walk cannot leave the
// volume even when a directory is swapped for a symlink meanwhile. A directory
// on another filesystem is a mount inside the volume and is left alone.
func chownVolume(dir string, uid, gid uint32, lchown func(dir *os.Root, name string, uid, gid int) error) (bool, error) {
	if uid == 0 {
		return false, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	_, top, err := volumeLstat(root, ".")
	if err != nil {
		return false, err
	}
	if top.Uid == uid {
		return false, nil
	}

	walk := &volumeWalk{uid: int(uid), gid: int(gid), top: top, lchown: lchown}
	walk.chownEntries(root, 1)
	if walk.failed > 0 {
		return false, fmt.Errorf("%d entries kept their owner, the first: %w", walk.failed, walk.firstErr)
	}
	if err := lchown(root, ".", int(uid), int(gid)); err != nil {
		return false, err
	}
	return true, nil
}

type volumeWalk struct {
	uid, gid int
	top      *syscall.Stat_t
	lchown   func(dir *os.Root, name string, uid, gid int) error
	failed   int
	firstErr error
}

func (w *volumeWalk) fail(dir *os.Root, name string, err error) {
	// An entry another app sharing the volume removed meanwhile needs no change.
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if w.failed++; w.firstErr == nil {
		w.firstErr = fmt.Errorf("%s: %w", filepath.Join(dir.Name(), name), err)
	}
}

// chownEntries changes the owner of everything in dir, depth levels below the
// volume's top. A failure is counted and the walk goes on.
func (w *volumeWalk) chownEntries(dir *os.Root, depth int) {
	list, err := dir.Open(".")
	if err != nil {
		w.fail(dir, "", err)
		return
	}
	defer list.Close()
	for {
		entries, err := list.ReadDir(1024)
		for _, entry := range entries {
			w.chownEntry(dir, entry.Name(), depth)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				w.fail(dir, "", err)
			}
			return
		}
	}
}

func (w *volumeWalk) chownEntry(dir *os.Root, name string, depth int) {
	isDir, st, err := volumeLstat(dir, name)
	if err != nil {
		w.fail(dir, name, err)
		return
	}
	if isDir && st.Dev != w.top.Dev {
		return
	}
	if err := w.lchown(dir, name, w.uid, w.gid); err != nil {
		w.fail(dir, name, err)
	}
	if !isDir {
		return
	}
	if depth >= maxVolumeDepth {
		w.fail(dir, name, fmt.Errorf("directories nest deeper than %d levels", maxVolumeDepth))
		return
	}
	sub, err := dir.OpenRoot(name)
	if err != nil {
		w.fail(dir, name, err)
		return
	}
	defer sub.Close()
	w.chownEntries(sub, depth+1)
}

// volumeLstat reads an entry's type, owner and device without following a
// symlink.
func volumeLstat(dir *os.Root, name string) (isDir bool, st *syscall.Stat_t, err error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return false, nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, nil, errors.New("file owner is unavailable on this platform")
	}
	return info.IsDir(), st, nil
}
