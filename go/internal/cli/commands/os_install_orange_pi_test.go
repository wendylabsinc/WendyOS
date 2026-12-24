//go:build darwin || linux || windows

package commands

import "testing"

const orangePi5ProDeviceType = "orange-pi-5-pro"

func TestOrangePi5ProIsADiskImageBoard(t *testing.T) {
	// The picker names boards from the manifest key, the discover table from
	// deviceTypeNames; both must agree.
	if got := humanReadableDeviceType(orangePi5ProDeviceType); got != "Orange Pi 5 Pro" {
		t.Errorf("display name = %q", got)
	}
	if got := humanizeDeviceKey(orangePi5ProDeviceType); got != humanReadableDeviceType(orangePi5ProDeviceType) {
		t.Errorf("picker name %q differs from the display name", got)
	}
	if got := installDeviceArchitecture(orangePi5ProDeviceType); got != "arm64" {
		t.Errorf("architecture = %q, want arm64", got)
	}
	if isFlashBundleDeviceType(orangePi5ProDeviceType) || installedFromFlashBundle(deviceInfo{Key: orangePi5ProDeviceType}) {
		t.Error("the Orange Pi image is a plain disk image, not a flash bundle")
	}
	if installsFromFlashpack(orangePi5ProDeviceType, deviceVersion{}) {
		t.Error("the Orange Pi image must not take the Jetson flashpack path")
	}
	// The tour's substring heuristic would steer the user to an NVMe enclosure.
	if deviceUsesNVMe(orangePi5ProDeviceType) {
		t.Error("the tour treats the Orange Pi as an NVMe-only board")
	}
}
