//go:build !linux

package nanproxy

import (
	"fmt"
	"os"
)

// pinSocket has no descriptor to pin with off Linux, where the agent serves no
// nan apps: it checks that path is a socket and answers by name. See the Linux
// implementation.
func pinSocket(path string) (address string, unpin func(), err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return "", nil, fmt.Errorf("%s is not a socket", path)
	}
	return path, func() {}, nil
}
