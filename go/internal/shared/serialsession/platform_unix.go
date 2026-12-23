//go:build !windows

package serialsession

import (
	"errors"
	"os"
	"syscall"
)

func absentEndpoint(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.ECONNREFUSED)
}

func readPortInstance(path string) (portInstance, error) {
	info, err := os.Stat(path)
	return portInstance{node: info}, err
}
