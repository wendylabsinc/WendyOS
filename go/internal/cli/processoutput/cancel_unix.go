//go:build darwin || linux

package processoutput

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// stopGrace is how long a cancelled build has to clean up before it is killed.
// A git command killed at once leaves lock files in the component cache that
// all ESP-IDF projects share, which fail the next builds.
var stopGrace = 3 * time.Second

func configureCancellation(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		if err := syscall.Kill(group, syscall.SIGTERM); errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		} else if err != nil {
			return err
		}
		for deadline := time.Now().Add(stopGrace); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if syscall.Kill(group, 0) != nil {
				return nil
			}
		}
		if err := syscall.Kill(group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
}
