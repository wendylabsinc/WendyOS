package oci

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
)

// DeviceAccessGID opens the usb, i2c, gpio, spi and vcio nodes that a host
// leaves to root. Only apps with such an entitlement get the group, and their
// device cgroup still decides which devices they can open.
const DeviceAccessGID uint32 = 2004

const usbWatchRetry = 30 * time.Second

// deviceGroups lists the groups that open the device nodes at or below path
// once GrantDeviceAccess has run. Tests replace it to simulate other boards.
var deviceGroups = func(path string) []uint32 {
	var groups []uint32
	_ = walkDeviceNodes(path, func(_ string, _ fs.FileInfo, gid uint32) error {
		if gid == 0 {
			gid = DeviceAccessGID
		}
		groups = appendUnique(groups, gid)
		return nil
	})
	return groups
}

func addDeviceAccess(spec *Spec, path string) {
	for _, gid := range deviceGroups(path) {
		spec.Process.User.AdditionalGids = appendUnique(spec.Process.User.AdditionalGids, gid)
	}
}

// IsAppDevicePath reports whether path is a bind source whose access
// GrantDeviceAccess manages. The camera's mount of all of /dev is not one.
func IsAppDevicePath(path string) bool {
	if path != filepath.Clean(path) {
		return false
	}
	if path == usbDeviceDir || path == vcioDevicePath {
		return true
	}
	for _, prefix := range []string{"/dev/i2c-", "/dev/gpiochip", "/dev/spidev"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// GrantDeviceAccess gives the nodes at or below path that belong to the root
// group to DeviceAccessGID. Nodes with a group of their own are left alone.
// The kernel recreates nodes at every boot, so this runs at every app start.
func GrantDeviceAccess(path string) error {
	return walkDeviceNodes(path, func(node string, info fs.FileInfo, gid uint32) error {
		if gid != 0 {
			return nil
		}
		if err := os.Lchown(node, -1, int(DeviceAccessGID)); err != nil {
			return ignoreUnplugged(err)
		}
		return ignoreUnplugged(os.Chmod(node, info.Mode().Perm()|0o060))
	})
}

// WatchUSBAccess applies GrantDeviceAccess to USB devices that are plugged in,
// or reset under a new number, while apps run. It returns when ctx ends.
func WatchUSBAccess(ctx context.Context, logger *zap.Logger) {
	for ctx.Err() == nil {
		// A host without a USB bus may still gain one, so keep looking.
		if err := watchUSBAccess(ctx); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Warn("watching USB devices failed; retrying", zap.Error(err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(usbWatchRetry):
		}
	}
}

func watchUSBAccess(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()
	// Watch before granting, so a node created in between is not missed.
	scan := func(path string) error {
		err := filepath.WalkDir(path, func(dir string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			return watcher.Add(dir)
		})
		if err != nil {
			return err
		}
		return GrantDeviceAccess(path)
	}
	if err := scan(usbDeviceDir); err != nil {
		return err
	}
	for {
		path := usbDeviceDir
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-watcher.Events:
			if !ok {
				return errors.New("USB device watch closed")
			}
			if !event.Has(fsnotify.Create) && !event.Has(fsnotify.Chmod) {
				continue
			}
			path = event.Name
		case err, ok := <-watcher.Errors:
			if !ok {
				return errors.New("USB device watch closed")
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return err
			}
		}
		if err := ignoreUnplugged(scan(path)); err != nil {
			return err
		}
	}
}

func walkDeviceNodes(path string, visit func(node string, info fs.FileInfo, gid uint32) error) error {
	return filepath.WalkDir(path, func(node string, entry fs.DirEntry, err error) error {
		if err != nil {
			return ignoreUnplugged(err)
		}
		if entry.Type()&fs.ModeCharDevice == 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return ignoreUnplugged(err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: no owner information", node)
		}
		return visit(node, info, stat.Gid)
	})
}

func ignoreUnplugged(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
