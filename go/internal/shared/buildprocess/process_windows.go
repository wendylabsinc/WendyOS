package buildprocess

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

func configure(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// Windows may reuse the PID after Wait. Never taskkill a reaped leader.
func reap(*exec.Cmd) {}
