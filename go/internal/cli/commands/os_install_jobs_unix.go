//go:build darwin || linux

package commands

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func installJobPrivileges(ctx context.Context, j *onboarding.Job) error {
	if os.Geteuid() == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "sudo", "-n", "true").Run(); err == nil {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return fmt.Errorf("administrator access is required. In a terminal, run sudo %s install jobs resume --job-root %s --job-id %s --target-id %s --confirm-erase%s; this continues the same job after password entry", agentdial.ShellQuoteArg(self), agentdial.ShellQuoteArg(j.StorePath), j.ID, j.Target.Fingerprint, installJobInternalFlag(j))
}

func installJobInternalFlag(j *onboarding.Job) string {
	if j.Plan.Method != "usb-recovery" && !j.Target.Removable {
		return " --confirm-internal"
	}
	return ""
}

func installJobProcess(self string, args []string) *exec.Cmd {
	var cmd *exec.Cmd
	if os.Geteuid() == 0 {
		cmd = exec.Command(self, args...)
	} else {
		cmd = exec.Command("sudo", append([]string{"-n", thorSudoPreserveEnv, self}, args...)...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if base, err := os.UserCacheDir(); err == nil {
		cmd.Env = pinCacheDirEnv(os.Environ(), base)
	}
	return cmd
}
