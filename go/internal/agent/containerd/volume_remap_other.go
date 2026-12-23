//go:build !linux

package containerd

import (
	"errors"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func checkRemappedMount(string, []specs.LinuxIDMapping, []specs.LinuxIDMapping) error {
	return errors.New("ID-mapped mounts need Linux")
}
