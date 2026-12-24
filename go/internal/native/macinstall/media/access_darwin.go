//go:build darwin && !ios

package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/native/macinstall/diskaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/t234"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// Attachment binds the reviewed job to one raw node, even when the
// replacement card presents identical model, capacity and reader metadata.
type Attachment struct{ node os.FileInfo }

func Capture(id string) (Attachment, error) {
	if !wholeDisk.MatchString(id) {
		return Attachment{}, errors.New("expected a whole disk")
	}
	node, err := rawNode(strings.Replace(id, "/dev/disk", "/dev/rdisk", 1))
	return Attachment{node}, err
}

func (a Attachment) Check(id string) error {
	current, err := Capture(id)
	if err != nil {
		return err
	}
	if a.node == nil || !sameDevice(a.node, current.node) {
		return errors.New("the reviewed drive was replaced, review the target again")
	}
	return nil
}

var statNode = os.Lstat

func rawNode(path string) (os.FileInfo, error) {
	info, err := statNode(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return nil, errors.New("expected a raw disk device")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Birthtimespec.Sec <= 0 {
		return nil, errors.New("cannot establish raw disk attachment time")
	}
	return info, nil
}

// An unplugged disk's BSD name can be reused before authorization returns.
func sameDevice(a, b os.FileInfo) bool {
	x, ok := a.Sys().(*syscall.Stat_t)
	y, ok2 := b.Sys().(*syscall.Stat_t)
	return ok && ok2 && x.Dev == y.Dev && x.Ino == y.Ino && x.Rdev == y.Rdev && x.Birthtimespec == y.Birthtimespec
}

func sameNode(path string, before os.FileInfo) error {
	after, err := rawNode(path)
	if err != nil {
		return err
	}
	if !sameDevice(before, after) {
		return errors.New("the raw disk was replaced")
	}
	return nil
}

func diskutil(ctx context.Context, action, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", action, id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("diskutil %s %s: %w (%s)", action, id, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Only physical external drives and removable cards in built-in readers
// are eligible. An ejectable flag alone is insufficient for an internal disk.
func eligible(info string, id string) bool {
	fields := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return fields["Device Node"] == id && fields["Whole"] == "Yes" &&
		fields["Device Block Size"] == "512 Bytes" &&
		(fields["Device Location"] == "External" || (fields["Device Location"] == "Internal" && fields["Removable Media"] == "Removable"))
}

func mounted(mounts, id string) bool {
	for _, line := range strings.Split(mounts, "\n") {
		dev, _, ok := strings.Cut(line, " on ")
		if ok && (dev == id || strings.HasPrefix(dev, id+"s")) {
			return true
		}
	}
	return false
}

func authorize(ctx context.Context, j *onboarding.Job, d hostmedia.Drive, before os.FileInfo) (*os.File, error) {
	check := func() error {
		if err := installjobs.RecheckTarget(ctx, j); err != nil {
			return err
		}
		out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", d.DevicePath).Output()
		if err != nil {
			return err
		}
		if !eligible(string(out), d.DevicePath) {
			return errors.New("expected a whole external drive or removable card with 512-byte logical sectors")
		}
		return sameNode(d.RawPath, before)
	}
	if err := check(); err != nil {
		return nil, err
	}
	if err := diskutil(ctx, "unmountDisk", d.DevicePath); err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	f, err := diskaccess.Open(ctx, d.RawPath)
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !sameDevice(before, info) {
		f.Close()
		return nil, errors.New("macOS authorized a different device")
	}
	capacity, err := t234.BlockDeviceSize(f)
	if err != nil || capacity != d.SizeBytes {
		f.Close()
		return nil, errors.New("authorized disk capacity could not be verified")
	}
	out, err := exec.CommandContext(ctx, "/sbin/mount").Output()
	if err != nil || mounted(string(out), d.DevicePath) {
		f.Close()
		return nil, errors.New("could not confirm all volumes are unmounted, close applications using the drive and try again")
	}
	return f, nil
}
