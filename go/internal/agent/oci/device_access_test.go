package oci

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// A bind mount keeps the host node's permissions, and apps are not root.
// Raspberry Pi images give these nodes their own groups; Jetson images leave
// them to root.
func TestDeviceEntitlementsAddTheGroupThatOpensTheNode(t *testing.T) {
	previousGroups, previousStat, previousVCIO := deviceGroups, statDeviceNode, vcioDevicePath
	t.Cleanup(func() { deviceGroups, statDeviceNode, vcioDevicePath = previousGroups, previousStat, previousVCIO })
	statDeviceNode = func(string) (int64, int64, error) { return i2cMajor, 1, nil }
	vcioDevicePath = t.TempDir()

	for _, host := range []struct {
		name   string
		groups []uint32
		want   uint32
	}{
		{"node has its own group", []uint32{957}, 957},
		{"node left to root", []uint32{DeviceAccessGID}, DeviceAccessGID},
	} {
		deviceGroups = func(string) []uint32 { return host.groups }
		for name, apply := range map[string]func(*Spec){
			"usb":  applyUSB,
			"vcio": applyVCIO,
			"i2c": func(s *Spec) {
				if err := applyI2C(s, appconfig.Entitlement{Device: "i2c-1"}); err != nil {
					t.Fatal(err)
				}
			},
		} {
			spec := DefaultSpec("rootfs", nil)
			apply(spec)
			if !hasGID(spec, host.want) {
				t.Errorf("%s, %s: groups %v, want %d", name, host.name, spec.Process.User.AdditionalGids, host.want)
			}
		}
	}
}

// USB devices can be plugged in after the app is deployed.
func TestUSBEntitlementCoversDevicesPluggedInLater(t *testing.T) {
	previousGroups, previousDir := deviceGroups, usbDeviceDir
	t.Cleanup(func() { deviceGroups, usbDeviceDir = previousGroups, previousDir })
	usbDeviceDir = t.TempDir()
	deviceGroups = func(string) []uint32 { return nil }
	spec := DefaultSpec("rootfs", nil)
	applyUSB(spec)
	if !hasGID(spec, DeviceAccessGID) {
		t.Fatalf("groups %v, want %d", spec.Process.User.AdditionalGids, DeviceAccessGID)
	}
}

func TestAppDevicePathsExcludeOtherHostNodes(t *testing.T) {
	for path, want := range map[string]bool{
		"/dev/i2c-1": true, "/dev/gpiochip0": true, "/dev/spidev0.0": true, vcioDevicePath: true, usbDeviceDir: true,
		"/dev": false, "/dev/sda": false, "/dev/mem": false, "/dev/i2c-1/../mem": false, "/data/i2c-1": false,
	} {
		if got := IsAppDevicePath(path); got != want {
			t.Errorf("IsAppDevicePath(%q) = %t, want %t", path, got, want)
		}
	}
}
