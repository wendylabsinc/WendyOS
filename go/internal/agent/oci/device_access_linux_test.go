package oci

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

func testDeviceNode(t *testing.T, path string, mode os.FileMode, gid int) {
	t.Helper()
	if err := unix.Mknod(path, unix.S_IFCHR|0o600, int(unix.Mkdev(1, 3))); err != nil {
		t.Skipf("creating a device node needs root: %v", err)
	}
	if err := os.Chown(path, 0, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func nodeAccess(t *testing.T, path string) (gid uint32, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Gid, info.Mode().Perm()
}

func TestGrantDeviceAccessOnlyChangesNodesLeftToRoot(t *testing.T) {
	dir := t.TempDir()
	rootOnly, grouped, file := filepath.Join(dir, "root"), filepath.Join(dir, "grouped"), filepath.Join(dir, "file")
	testDeviceNode(t, rootOnly, 0o600, 0)
	testDeviceNode(t, grouped, 0o640, 957)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GrantDeviceAccess(dir); err != nil {
		t.Fatal(err)
	}
	if gid, mode := nodeAccess(t, rootOnly); gid != DeviceAccessGID || mode != 0o660 {
		t.Errorf("root-only node is now group %d mode %o", gid, mode)
	}
	if gid, mode := nodeAccess(t, grouped); gid != 957 || mode != 0o640 {
		t.Errorf("node with its own group changed to group %d mode %o", gid, mode)
	}
	if gid, mode := nodeAccess(t, file); gid != 0 || mode != 0o600 {
		t.Errorf("regular file changed to group %d mode %o", gid, mode)
	}
	if err := GrantDeviceAccess(filepath.Join(dir, "absent")); err != nil {
		t.Errorf("absent device: %v", err)
	}
}

// A device that is plugged in, or resets under a new number, while its app
// runs must open like the ones present at start.
func TestWatchUSBAccessGrantsPluggedInDevices(t *testing.T) {
	previous := usbDeviceDir
	t.Cleanup(func() { usbDeviceDir = previous })
	usbDeviceDir = t.TempDir()
	bus := filepath.Join(usbDeviceDir, "001")
	if err := os.Mkdir(bus, 0o755); err != nil {
		t.Fatal(err)
	}
	testDeviceNode(t, filepath.Join(bus, "001"), 0o664, 0)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); WatchUSBAccess(ctx, zap.NewNop()) }()
	t.Cleanup(func() { cancel(); <-done })

	granted := func(path string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			gid, mode := nodeAccess(t, path)
			if gid == DeviceAccessGID && mode&0o060 == 0o060 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s is still group %d mode %o", path, gid, mode)
			}
		}
	}
	granted(filepath.Join(bus, "001"))
	testDeviceNode(t, filepath.Join(bus, "002"), 0o664, 0)
	granted(filepath.Join(bus, "002"))
	// udev may reset the node after the kernel creates it.
	if err := os.Chown(filepath.Join(bus, "002"), 0, 0); err != nil {
		t.Fatal(err)
	}
	granted(filepath.Join(bus, "002"))
	newBus := filepath.Join(usbDeviceDir, "002")
	if err := os.Mkdir(newBus, 0o755); err != nil {
		t.Fatal(err)
	}
	testDeviceNode(t, filepath.Join(newBus, "001"), 0o664, 0)
	granted(filepath.Join(newBus, "001"))
}
