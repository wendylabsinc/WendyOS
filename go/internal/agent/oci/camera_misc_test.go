package oci

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/board"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// stubJetsonCameraNodes stands in for a Jetson whose camera stack exposes the
// named nodes with the given major:minor, and returns the directory they are
// in.
func stubJetsonCameraNodes(t *testing.T, nodes map[string][2]int64) string {
	t.Helper()
	dir := t.TempDir()
	numbers := map[string][2]int64{}
	for name, pair := range nodes {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		numbers[p] = pair
	}
	origCamera, origJetson, origStat, origBoard := cameraExtraGlobs, jetsonExtraGlobs, statGlobNode, boardDetect
	t.Cleanup(func() {
		cameraExtraGlobs, jetsonExtraGlobs, statGlobNode, boardDetect = origCamera, origJetson, origStat, origBoard
	})
	cameraExtraGlobs = nil
	jetsonExtraGlobs = []string{filepath.Join(dir, "nvhost-*"), filepath.Join(dir, "nvmap")}
	statGlobNode = func(p string) (int64, int64, error) {
		if pair, ok := numbers[p]; ok {
			return pair[0], pair[1], nil
		}
		return 0, 0, os.ErrNotExist
	}
	boardDetect = func() board.Info { return board.Info{Kind: board.Jetson} }
	return dir
}

func allowsWholeMajor(spec *Spec, major int64) bool {
	for _, rule := range spec.Linux.Resources.Devices {
		if rule.Allow && rule.Major != nil && *rule.Major == major && rule.Minor == nil {
			return true
		}
	}
	return false
}

// /dev/nvmap is a misc device. Every minor of the misc major is some other
// driver (uinput, the watchdog, kvm, device-mapper control), so the camera
// entitlement must grant the one node, not the major.
func TestApplyCamera_GrantsAMiscDeviceByItsOwnMinor(t *testing.T) {
	dir := stubJetsonCameraNodes(t, map[string][2]int64{"nvmap": {10, 260}, "nvhost-vi": {498, 3}})
	spec := entitledSpec(t, appconfig.Entitlement{Type: appconfig.EntitlementCamera})

	if allowsWholeMajor(spec, 10) {
		t.Fatal("the camera entitlement allows every misc device on the host")
	}
	if !hasMajorMinorRule(spec, 10, 260) {
		t.Fatal("/dev/nvmap itself (10:260) is not allowed")
	}
	// A driver's own major holds only that driver's nodes, and hot-plug
	// re-mints their minors, so it stays a whole-major grant.
	if !allowsWholeMajor(spec, 498) {
		t.Error("the nvhost major is no longer allowed as a whole")
	}
	// The minor is assigned at boot; the record lets a later start find it
	// again.
	var recorded bool
	for _, pin := range decodePinnedDevices(spec) {
		if pin.Path == filepath.Join(dir, "nvmap") && pin.Major == 10 && pin.Minor == 260 {
			recorded = true
		}
	}
	if !recorded {
		t.Errorf("no pin recorded for nvmap: %+v", decodePinnedDevices(spec))
	}
}

// What a glob matches is whatever is in the host's /dev. A symlink must not
// lend its target's major to the container, and a directory has none.
func TestAllowMajorsFromGlob_SkipsWhatIsNotADeviceNode(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(os.DevNull, filepath.Join(dir, "media0")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "media1"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := DefaultSpec("/rootfs", []string{"/bin/sh"})
	before := len(spec.Linux.Resources.Devices)

	allowMajorsFromGlob(spec, filepath.Join(dir, "media*"))

	if added := spec.Linux.Resources.Devices[before:]; len(added) != 0 {
		t.Fatalf("a symlink and a directory were granted device access: %+v", added)
	}
}

// A camera app made by an earlier agent on a Jetson holds the whole misc
// major. Its next start trades that for the nodes the camera stack uses.
func TestNarrowMiscMajorGrant_ReplacesTheWholeMajorWithTheCameraNodes(t *testing.T) {
	stubJetsonCameraNodes(t, map[string][2]int64{"nvmap": {10, 260}})
	spec := DefaultSpec("/rootfs", []string{"/bin/sh"})
	misc, v4l2 := int64(10), int64(81)
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
		LinuxDeviceCgroup{Allow: true, Type: "c", Major: &v4l2, Access: "rw"},
		LinuxDeviceCgroup{Allow: true, Type: "c", Major: &misc, Access: "rw"},
	)

	if !NarrowMiscMajorGrant(spec) {
		t.Fatal("a spec holding the whole misc major was reported unchanged")
	}
	if allowsWholeMajor(spec, 10) {
		t.Error("the whole misc major is still allowed")
	}
	if !hasMajorMinorRule(spec, 10, 260) {
		t.Error("/dev/nvmap (10:260) is not allowed")
	}
	if !allowsWholeMajor(spec, 81) {
		t.Error("the V4L2 major was removed with it")
	}
	if NarrowMiscMajorGrant(spec) {
		t.Error("a second pass changed the spec again")
	}
}
