package services

import (
	"runtime"
	"testing"

	"go.uber.org/zap"
)

// Enrollment records these fields from GetDeviceInfo, and each presence renewal
// refreshes them from PresenceHardware. If the two read them differently, Cloud
// shows one value after enrollment and another a few minutes later.
func TestPresenceHardwareMatchesDeviceInfo(t *testing.T) {
	info, err := NewDeviceInfoService(zap.NewNop(), &mockHardwareDiscoverer{}).GetDeviceInfo(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hw := PresenceHardware()
	for _, f := range []struct{ name, got, want string }{
		{"OS version", hw.GetOsVersion(), info.GetOsVersion()},
		{"kernel version", hw.GetKernelVersion(), info.GetKernelVersion()},
		{"L4T version", hw.GetL4TVersion(), info.GetL4TVersion()},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
	if runtime.GOOS == "linux" && hw.GetKernelVersion() == "" {
		t.Error("no kernel version on Linux")
	}
	// Absent means "could not read" in the contract, so an unread field must
	// be unset rather than empty.
	for name, field := range map[string]*string{"OS version": hw.OsVersion, "kernel version": hw.KernelVersion, "L4T version": hw.L4TVersion} {
		if field != nil && *field == "" {
			t.Errorf("%s is set but empty", name)
		}
	}
}
