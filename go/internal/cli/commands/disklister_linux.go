//go:build linux

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
)

var buildLsblkArgs = func(devPath string) []string {
	return []string{"lsblk", "--json", "-l", "-o", "NAME,MOUNTPOINT", devPath}
}

// lsblkCmd is the function used to run lsblk for partition enumeration.
// It is a package-level variable so tests can inject a fake implementation
// without spawning a real process.
var lsblkCmd = func(devPath string) ([]byte, error) {
	args := buildLsblkArgs(devPath)
	return exec.Command(args[0], args[1:]...).Output()
}

// umountCmd is the function used to unmount a single mountpoint path.
// It is a package-level variable so tests can inject a mock that records
// calls without invoking privileged host commands.
var umountCmd = func(mountpoint string) ([]byte, error) {
	return exec.Command("sudo", "umount", mountpoint).CombinedOutput()
}

func maxMountpointDepth(dev hostmedia.LSBLKDevice) int {
	d := strings.Count(dev.Mountpoint, "/")
	for _, child := range dev.Children {
		if cd := maxMountpointDepth(child); cd > d {
			d = cd
		}
	}
	return d
}

// unmountDisk unmounts all partitions on a disk before writing.
func unmountDisk(devPath string) error {
	// Enumerate partitions via lsblk and unmount each one.
	// The -l flag requests flat (list) output so every partition appears as a
	// top-level entry in blockdevices rather than being nested under a parent
	// disk's "children" array.  Without -l, partitions are silently dropped
	// because older code did not recurse into children.  We also keep the
	// Children field on hostmedia.LSBLKDevice and recurse in unmountLsblkDevice as a
	// defence-in-depth measure for lsblk versions that ignore -l.
	out, err := lsblkCmd(devPath)
	if err != nil {
		return fmt.Errorf("lsblk %s: %w", devPath, err)
	}

	var result hostmedia.LSBLKOutput
	if err := json.Unmarshal(out, &result); err != nil {
		return fmt.Errorf("parsing lsblk output for %s: %w", devPath, err)
	}

	// Sort devices so that deeper mountpoints are unmounted first.
	// This prevents a parent mount from being busy when we try to unmount it
	// because a child mountpoint beneath it is still active.
	// maxMountpointDepth is used so that a device with no mountpoint itself but
	// with deeply-nested children is still sorted correctly.
	sort.Slice(result.Blockdevices, func(i, j int) bool {
		di := maxMountpointDepth(result.Blockdevices[i])
		dj := maxMountpointDepth(result.Blockdevices[j])
		return di > dj // deeper first; empty mountpoints (di==0) sort last
	})

	var firstErr error
	for _, dev := range result.Blockdevices {
		if err := unmountLsblkDevice(dev); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func unmountLsblkDevice(dev hostmedia.LSBLKDevice) error {
	// Children first: a parent mount cannot be unmounted until all child
	// mounts beneath it are gone.  Recurse into children before attempting to
	// unmount this node.  Collect the first error but continue visiting ALL
	// siblings so that a single failure does not leave subsequent partitions
	// mounted.
	// Sort children so that deeper mountpoints are unmounted first.
	// This mirrors the top-level sort in unmountDisk and prevents EBUSY when
	// two sibling children have nested mountpoints (e.g. /mnt/disk and
	// /mnt/disk/sub): the deeper one must be unmounted before the shallower.
	sort.Slice(dev.Children, func(i, j int) bool {
		di := maxMountpointDepth(dev.Children[i])
		dj := maxMountpointDepth(dev.Children[j])
		return di > dj // deeper first; empty mountpoints (di==0) sort last
	})

	var firstErr error
	for _, child := range dev.Children {
		if err := unmountLsblkDevice(child); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// Then unmount self.  Unmount by mountpoint rather than device path so
	// that device-mapper entries (e.g. mapper/data → /dev/mapper/data) and
	// dm-* nodes are handled correctly.  The mountpoint is always the right
	// argument to pass to umount when it is known.
	if dev.Mountpoint != "" {
		if out, err := umountCmd(dev.Mountpoint); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("unmounting %s: %w\n%s", dev.Mountpoint, err, out)
		}
	}
	return firstErr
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
	cmd := mediaCommand(ctx, append([]string{self, "__bmap-write", "--device", d.DevicePath, "--bmap", bmapPath}, bmapWriteArgs(fit)...)...)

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
		"--device", d.DevicePath, "--bmap", bmapPath, "--source", sourcePath,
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

	bs := "bs=4M"
	if d.StorageType == StorageNVMe {
		bs = "bs=64M"
	}
	ddArgs := []string{"dd", fmt.Sprintf("of=%s", d.DevicePath), bs, "status=progress", "conv=fdatasync"}
	if d.StorageType == StorageNVMe {
		ddArgs = append(ddArgs, "oflag=direct")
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

	if err := ctx.Err(); err != nil {
		return err
	}
	return finishImageWrite(d, fit)
}

// Linux writers already unmount their target; macOS preparation is unnecessary.
func unmountBeforeWrite(_ drive) error { return nil }
