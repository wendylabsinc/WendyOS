//go:build darwin || linux

package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"

	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// Let sudo relay termination to the actual writer and wait for it. Killing
// the supervisor with SIGKILL could orphan a privileged seekable writer.
func mediaCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sudo", args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	return cmd
}

// Job workers already run elevated. Keep the checked device open and pass
// that descriptor to dd so a reused path cannot redirect the image copy.
func writeJobImage(ctx context.Context, r io.Reader, d drive, job *onboarding.Job) (err error) {
	raw := d.DevicePath
	if runtime.GOOS == "darwin" {
		raw = strings.Replace(raw, "/dev/disk", "/dev/rdisk", 1)
		if !validDarwinRawDiskPath.MatchString(raw) {
			return fmt.Errorf("invalid raw disk path %q", raw)
		}
	}
	if d.RawPath != raw {
		return errors.New("unexpected raw drive path")
	}
	if err := unmountDisk(d.DevicePath); err != nil {
		return err
	}
	f, err := os.OpenFile(raw, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := installjobs.RecheckTarget(ctx, job); err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(raw)
	if err != nil {
		return err
	}
	if opened.Mode()&os.ModeDevice == 0 || !os.SameFile(opened, current) {
		return errors.New("opened drive no longer matches the authorized target")
	}
	cmd := exec.CommandContext(ctx, "dd", "bs=4194304", "iflag=fullblock")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, f, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("writing image: %w", err)
	}
	err = f.Sync()
	if errors.Is(err, syscall.ENOTTY) && runtime.GOOS == "darwin" {
		return exec.Command("sync").Run()
	}
	return err
}
