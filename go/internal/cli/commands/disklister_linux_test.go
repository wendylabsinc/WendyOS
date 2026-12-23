//go:build linux

package commands

import (
	"fmt"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
)

// TestUnmountLsblkDeviceRecursesIntoChildren verifies that unmountLsblkDevice
// attempts to unmount ALL nested child partitions, not just the first one.
// A mock umountCmd records every path that was passed to it, allowing the test
// to assert that both sdb1 and sdb2 were attempted without invoking any
// privileged host commands.
func TestUnmountLsblkDeviceRecursesIntoChildren(t *testing.T) {
	// Install a mock that records calls and returns a simulated error so
	// unmountLsblkDevice behaves as if umount failed (normal in unit tests).
	var attempted []string
	orig := umountCmd
	umountCmd = func(mountpoint string) ([]byte, error) {
		attempted = append(attempted, mountpoint)
		return []byte("mock error"), fmt.Errorf("exit status 1")
	}
	defer func() { umountCmd = orig }()

	parent := hostmedia.LSBLKDevice{
		Name:       "sdb",
		Type:       "disk",
		Mountpoint: "", // parent disk itself is not mounted
		Children: []hostmedia.LSBLKDevice{
			{
				Name:       "sdb1",
				Type:       "part",
				Mountpoint: "/boot/efi",
			},
			{
				Name:       "sdb2",
				Type:       "part",
				Mountpoint: "/media/user/data",
			},
		},
	}

	err := unmountLsblkDevice(parent)
	if err == nil {
		t.Fatal("expected an error (mock umountCmd always fails), got nil — recursive unmount may not have been attempted")
	}

	// Verify that BOTH child mountpoints were attempted.  We check the
	// recorded attempted slice rather than the error message because the depth
	// sort may cause either child to be processed first, meaning only the
	// deeper one's path ends up in firstErr.
	if len(attempted) != 2 {
		t.Fatalf("expected 2 unmount attempts, got %d (attempted: %v)", len(attempted), attempted)
	}
	wantAttempted := map[string]bool{"/boot/efi": false, "/media/user/data": false}
	for _, p := range attempted {
		if _, ok := wantAttempted[p]; ok {
			wantAttempted[p] = true
		}
	}
	for path, seen := range wantAttempted {
		if !seen {
			t.Errorf("unmount was not attempted for %s (attempted: %v) — recursion stopped after first failure", path, attempted)
		}
	}
}

// TestUnmountDiskCallsLsblkCmd verifies that unmountDisk calls the injected
// lsblkCmd with the target device path and then unmounts the partitions
// returned in the JSON payload via umountCmd.  The -l flag coverage (flat
// output mode) is verified separately by TestLsblkArgsIncludeFlatFlag.
func TestUnmountDiskCallsLsblkCmd(t *testing.T) {
	const fakeJSON = `{
		"blockdevices": [
			{"name": "sdb",  "mountpoint": null},
			{"name": "sdb1", "mountpoint": "/boot/efi"},
			{"name": "sdb2", "mountpoint": "/media/user/data"}
		]
	}`

	// Capture the device path forwarded to lsblkCmd.
	var capturedArgs []string
	origLsblk := lsblkCmd
	lsblkCmd = func(devPath string) ([]byte, error) {
		capturedArgs = append(capturedArgs, devPath)
		return []byte(fakeJSON), nil
	}
	defer func() { lsblkCmd = origLsblk }()

	var unmounted []string
	origUmount := umountCmd
	umountCmd = func(mountpoint string) ([]byte, error) {
		unmounted = append(unmounted, mountpoint)
		return nil, nil // success
	}
	defer func() { umountCmd = origUmount }()

	if err := unmountDisk("/dev/sdb"); err != nil {
		t.Fatalf("unmountDisk returned unexpected error: %v", err)
	}

	// lsblkCmd should have been called with the target device path.
	if len(capturedArgs) == 0 || capturedArgs[0] != "/dev/sdb" {
		t.Fatalf("lsblkCmd called with %v, want [\"/dev/sdb\"]", capturedArgs)
	}

	// Both mounted partitions must have been unmounted by mountpoint.
	wantUnmounted := map[string]bool{"/boot/efi": false, "/media/user/data": false}
	for _, p := range unmounted {
		if _, ok := wantUnmounted[p]; ok {
			wantUnmounted[p] = true
		}
	}
	for path, seen := range wantUnmounted {
		if !seen {
			t.Errorf("expected unmount of %s but it was not attempted (unmounted: %v)", path, unmounted)
		}
	}
}

// TestLsblkArgsIncludeFlatFlag verifies that buildLsblkArgs produces an
// argument list that contains the -l (flat/list) flag.  This test will fail
// if -l is ever removed from buildLsblkArgs, making the primary bug fix
// directly observable without requiring a real lsblk process.
func TestLsblkArgsIncludeFlatFlag(t *testing.T) {
	args := buildLsblkArgs("/dev/sdb")

	// The first element must be the command name.
	if len(args) == 0 {
		t.Fatal("buildLsblkArgs returned empty slice")
	}
	if args[0] != "lsblk" {
		t.Errorf("buildLsblkArgs(%q)[0] = %q, want \"lsblk\"", "/dev/sdb", args[0])
	}

	// The device path must be forwarded as the last argument.
	if args[len(args)-1] != "/dev/sdb" {
		t.Fatalf("buildLsblkArgs(%q) last arg = %q, want \"/dev/sdb\"", "/dev/sdb", args[len(args)-1])
	}

	// The -l flag must be present so lsblk returns a flat list of partitions
	// rather than a nested hierarchy.
	found := false
	for _, a := range args {
		if a == "-l" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("buildLsblkArgs(%q) = %v — missing required -l flag (flat output flag is the primary fix for WDY-774)", "/dev/sdb", args)
	}
}
