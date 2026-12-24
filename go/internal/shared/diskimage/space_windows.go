//go:build windows

package diskimage

import (
	"golang.org/x/sys/windows"
	"math"
)

// AvailableBytes reports the bytes available to the user on the volume holding
// path. ok=false when the free-space query fails, in which case the disk-space
// preflight is skipped.
func AvailableBytes(path string) (int64, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, false
	}
	var availToCaller, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &availToCaller, &total, &totalFree); err != nil {
		return 0, false
	}
	if availToCaller > math.MaxInt64 {
		availToCaller = math.MaxInt64
	}
	return int64(availToCaller), true
}
