//go:build darwin

package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// unmountTimeout bounds each diskutil unmount: a wedged FAT driver makes
// diskutil wait forever rather than fail.
const unmountTimeout = 30 * time.Second

// unmountDisk unmounts all volumes on a disk before writing.
// Falls back to force-unmount if the normal unmount fails or hangs.
func unmountDisk(devPath string) error {
	return unmountDarwinDisk(devPath, runWithTimeout)
}

func unmountDarwinDisk(devPath string, run preparationCommand) error {
	out, err := run(unmountTimeout, "/usr/bin/sudo", "-n", "/usr/sbin/diskutil", "unmountDisk", devPath)
	if err == nil {
		return nil
	}
	forceOut, forceErr := run(unmountTimeout, "/usr/bin/sudo", "-n", "/usr/sbin/diskutil", "unmountDisk", "force", devPath)
	if forceErr == nil {
		return nil
	}
	if errors.Is(forceErr, errCommandTimedOut) {
		return fmt.Errorf("unmounting %s: %w\n%s", devPath, forceErr, "Close apps using the card, remove and reinsert it, then retry.")
	}
	return fmt.Errorf("unmounting %s: %s\nClose Finder windows, Disk Utility, or any apps using the disk, then retry", devPath, string(forceOut)+string(out))
}

// unmountBeforeWrite releases the disk before the progress bar starts, so a
// hung unmount is reported as one instead of as a write stuck at 0%.
func unmountBeforeWrite(d drive) error {
	// Best effort: Spotlight left running only slows the write down.
	_ = stopTargetIndexing(d.DevicePath, runWithTimeout)
	return unmountDisk(d.DevicePath)
}

// writeImageWithBmap flashes the image to d using the block map. It re-execs
// this binary as `sudo wendy __bmap-write`, streaming the decompressed image to
// the helper's stdin; the helper seeks and writes only mapped ranges as root.
// progressFn receives cumulative uncompressed bytes fed to the helper.
func writeImageWithBmap(ctx context.Context, r io.Reader, totalSize int64, d drive, bmapPath string, fit imageFit, progressFn func(written int64)) error {
	if err := unmountDisk(d.DevicePath); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating wendy binary: %w", err)
	}
	cmd := mediaCommand(ctx, append([]string{self, "__bmap-write", "--device", d.RawPath, "--bmap", bmapPath}, bmapWriteArgs(fit)...)...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting bmap helper: %w", err)
	}

	cw := &countingWriter{w: stdin, progressFn: progressFn}
	copyErr := func() error {
		defer stdin.Close()
		_, err := io.Copy(cw, r)
		return err
	}()

	waitErr := cmd.Wait()
	if copyErr != nil {
		// A failure copying the (decompressed) image into the helper is the
		// root cause; the helper's non-zero exit is just the downstream effect
		// of its stdin closing early. Surface the copy error first.
		if waitErr != nil {
			return fmt.Errorf("streaming image to bmap helper: %w (helper: %v; %s)", copyErr, waitErr, stderr.String())
		}
		return fmt.Errorf("streaming image to bmap helper: %w", copyErr)
	}
	if waitErr != nil {
		if stderr.Len() > 0 {
			return fmt.Errorf("bmap write failed: %w\n%s", waitErr, stderr.String())
		}
		return fmt.Errorf("bmap write failed: %w", waitErr)
	}
	_ = totalSize
	exec.Command("sync").Run() //nolint:errcheck
	if err := ctx.Err(); err != nil {
		return err
	}
	return finishImageWrite(d, fit)
}

// writeImageWithBmapSeekable flashes via the seekable source: it re-execs
// `sudo wendy __bmap-write --source <zst> --bmap <bmap> --device <dev>`; the
// helper reads the source itself and writes mapped ranges as root. progressFn
// receives cumulative mapped bytes (scanned from the helper's stdout).
func writeImageWithBmapSeekable(ctx context.Context, sourcePath, bmapPath string, d drive, fit imageFit, progressFn func(int64)) error {
	if err := unmountDisk(d.DevicePath); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating wendy binary: %w", err)
	}
	cmd := mediaCommand(ctx, append([]string{self, "__bmap-write",
		"--device", d.RawPath, "--bmap", bmapPath, "--source", sourcePath,
		"--writers", strconv.Itoa(writersForStorage(d.StorageType))}, bmapWriteArgs(fit)...)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting bmap helper: %w", err)
	}
	scanBmapProgress(stdout, progressFn)
	if err := cmd.Wait(); err != nil {
		if stderr.Len() > 0 {
			return fmt.Errorf("bmap write failed: %w\n%s", err, stderr.String())
		}
		return fmt.Errorf("bmap write failed: %w", err)
	}
	exec.Command("sync").Run() //nolint:errcheck
	if err := ctx.Err(); err != nil {
		return err
	}
	return finishImageWrite(d, fit)
}

func writeImageToDisk(ctx context.Context, r io.Reader, totalSize int64, d drive, fit imageFit, progressFn func(written int64)) error {
	if err := unmountDisk(d.DevicePath); err != nil {
		return err
	}

	bs := "8m"
	if d.StorageType == StorageNVMe {
		bs = "64m"
	}

	ddArgs, err := darwinDDArgs(d.RawPath, bs)
	if err != nil {
		return err
	}

	cmd := mediaCommand(ctx, ddArgs...)
	cmd.Stdin = fit.LimitReader(r)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("creating stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting dd: %w", err)
	}

	var ddDiag string
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		ddDiag = scanDDProgress(stderr, progressFn)
	}()

	waitErr := cmd.Wait()
	<-scannerDone

	if waitErr != nil {
		if ddDiag != "" {
			return fmt.Errorf("writing image: %w\n%s", waitErr, ddDiag)
		}
		return fmt.Errorf("writing image: %w", waitErr)
	}

	// Sync to flush any remaining writes.
	exec.Command("sync").Run() //nolint:errcheck

	if err := ctx.Err(); err != nil {
		return err
	}
	return finishImageWrite(d, fit)
}

// ejectDisk ejects the disk once all post-flash operations are complete. A nil
// error means every volume is unmounted and the drive is safe to remove.
func ejectDisk(d drive) error {
	diskutil := func(args ...string) ([]byte, error) {
		return runWithTimeout(diskutilTimeout, "/usr/sbin/diskutil", args...)
	}
	return ejectWithDiskutil(d.DevicePath, diskutil, time.Sleep, func() bool { return drivePresent(d) }, os.Stdout)
}
