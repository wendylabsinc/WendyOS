//go:build darwin || linux

package diskimage

import (
	"golang.org/x/sys/unix"
)

// AvailableBytes reports the bytes available to the user on the volume holding
// path. ok=false when statfs fails or reports implausible values (buggy FUSE
// drivers), in which case the disk-space preflight is skipped.
func AvailableBytes(path string) (avail int64, ok bool) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, false
	}
	if stat.Bsize <= 0 {
		return 0, false // implausible block size: can't size the disk safely
	}
	avail = int64(stat.Bavail) * int64(stat.Bsize)
	if avail < 0 {
		return 0, false
	}
	return avail, true
}
