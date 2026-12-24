//go:build !windows

package buildprocess

import (
	"os/exec"
	"syscall"
)

func configure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// The leader can exit while descendants still own output pipes. CommandContext
// stops watching at leader exit, so also clean up the group after Wait.
func reap(cmd *exec.Cmd) { _ = cmd.Cancel() }
