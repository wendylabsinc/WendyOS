//go:build linux

package nanproxy

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// pinSocket opens the socket an app bound at path, without following a
// symlink, and returns an address that reaches that same socket whatever the
// app does to the path afterwards. The app owns the directory: sending by
// name would let it swap its socket for a symlink to another datagram socket
// on the host and have wpa_supplicant's words delivered there by the agent.
func pinSocket(path string) (address string, unpin func(), err error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return "", nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		_ = unix.Close(fd)
		return "", nil, fmt.Errorf("%s is not a socket", path)
	}
	return fmt.Sprintf("/proc/self/fd/%d", fd), func() { _ = unix.Close(fd) }, nil
}
