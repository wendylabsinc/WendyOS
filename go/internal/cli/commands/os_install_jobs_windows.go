//go:build windows

package commands

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"

	"github.com/wendylabsinc/wendy/go/onboarding"
)

func installJobPrivileges(_ context.Context, j *onboarding.Job) error {
	ok, err := isElevated()
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return fmt.Errorf("open an Administrator terminal and resume the same job with wendy install jobs resume --job-root %q --job-id %s --target-id %s --confirm-erase (also --confirm-internal for non-removable host media); prepare the board's Wendy WinUSB driver before recovery", j.StorePath, j.ID, j.Target.Fingerprint)
}

func installJobProcess(self string, args []string) *exec.Cmd {
	cmd := exec.Command(self, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000200 | 0x00000008}
	return cmd
}
