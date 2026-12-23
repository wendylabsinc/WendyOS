package oci

import (
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func entitledSpec(t *testing.T, entitlements ...appconfig.Entitlement) *Spec {
	t.Helper()
	spec := DefaultSpec("/rootfs", []string{"/bin/sh"})
	cfg := &appconfig.AppConfig{AppID: "test-app", Entitlements: entitlements}
	if err := ApplyEntitlements(spec, cfg, ApplyOptions{}); err != nil {
		t.Fatalf("ApplyEntitlements() error = %v", err)
	}
	return spec
}

func seccompRuleFor(spec *Spec, syscall string) (LinuxSyscall, bool) {
	for _, rule := range spec.Linux.Seccomp.Syscalls {
		if slices.Contains(rule.Names, syscall) {
			return rule, true
		}
	}
	return LinuxSyscall{}, false
}

func bindMountAt(t *testing.T, spec *Spec, destination string) Mount {
	t.Helper()
	for _, m := range spec.Mounts {
		if m.Destination == destination && m.Type == "bind" {
			return m
		}
	}
	t.Fatalf("no bind mount at %s", destination)
	return Mount{}
}

// clone3 passes its flags in a struct a seccomp filter cannot read, so the
// clone(CLONE_NEWUSER) rule does not cover it. It is refused outright, and with
// ENOSYS: libc then falls back to clone, where EPERM would fail every fork and
// thread in the container.
func TestDefaultSeccompRefusesClone3WithENOSYS(t *testing.T) {
	rule, ok := seccompRuleFor(DefaultSpec("/rootfs", []string{"/bin/sh"}), "clone3")
	if !ok {
		t.Fatal("clone3 is allowed: it creates a user namespace past the clone(CLONE_NEWUSER) rule")
	}
	if rule.Action != ActErrno || len(rule.Args) != 0 {
		t.Fatalf("clone3 rule = %+v; want an unconditional errno", rule)
	}
	if rule.ErrnoRet == nil || *rule.ErrnoRet != 38 {
		t.Fatalf("clone3 errno = %v; want 38 (ENOSYS), which makes libc fall back to clone", rule.ErrnoRet)
	}
}

// The build entitlement runs a nested container builder, which creates user
// namespaces by whichever call its libc prefers.
func TestApplyEntitlements_Build_AllowsClone3(t *testing.T) {
	spec := entitledSpec(t, appconfig.Entitlement{Type: appconfig.EntitlementBuild})
	if rule, ok := seccompRuleFor(spec, "clone3"); ok {
		t.Fatalf("build entitlement still refuses clone3: %+v", rule)
	}
}

// A recursive bind of the host's /sys carries debugfs, tracefs and configfs
// along with it, and "ro" covers only the top mount, so a host-network
// container could write to all three.
func TestApplyNetworkHostBindsSysWithoutItsSubmounts(t *testing.T) {
	for _, mode := range []string{"", "host", "host-admin"} {
		t.Run("mode="+mode, func(t *testing.T) {
			spec := entitledSpec(t, appconfig.Entitlement{Type: appconfig.EntitlementNetwork, Mode: mode})
			sys := bindMountAt(t, spec, "/sys")
			if slices.Contains(sys.Options, "rbind") {
				t.Errorf("/sys options = %v; a recursive bind exposes the host's debugfs, tracefs and configfs read-write", sys.Options)
			}
			for _, want := range []string{"bind", "ro"} {
				if !slices.Contains(sys.Options, want) {
					t.Errorf("/sys options = %v; want %q", sys.Options, want)
				}
			}
		})
	}
}

// The camera entitlement binds the host's /dev so hot-plugged cameras appear.
// A read-only mount still opens device nodes for reading and writing, but the
// container can no longer rename, remove or replace the host's nodes.
func TestApplyCameraBindsHostDevReadOnly(t *testing.T) {
	spec := entitledSpec(t, appconfig.Entitlement{Type: appconfig.EntitlementCamera})
	dev := bindMountAt(t, spec, "/dev")
	if slices.Contains(dev.Options, "rw") || !slices.Contains(dev.Options, "ro") {
		t.Fatalf("/dev options = %v; the host's device tree must be mounted read-only", dev.Options)
	}
}

func TestVendorMountAllowed(t *testing.T) {
	for hostPath, want := range map[string]bool{
		"/usr/lib/libcuda.so.1":           true,
		"/run/nvidia-persistenced/socket": true,
		"/run/dbusx":                      true,
		"/run/dbus":                       false,
		"/run/dbus/system_bus_socket":     false,
		"/var/run/dbus":                   false,
		"/usr/../run/dbus":                false,
		"/run/user/1000/pipewire":         false,
		// A directory that holds the bus exposes it just the same.
		"/run":      false,
		"/var/run/": false,
		"/":         false,
	} {
		if got := VendorMountAllowed(hostPath); got != want {
			t.Errorf("VendorMountAllowed(%q) = %v; want %v", hostPath, got, want)
		}
	}
}

func TestCameraWithDeviceDirectoryEntitlements(t *testing.T) {
	original := usbDeviceDir
	t.Cleanup(func() { usbDeviceDir = original })
	usbDeviceDir = t.TempDir()
	spec := entitledSpec(t,
		appconfig.Entitlement{Type: appconfig.EntitlementCamera},
		appconfig.Entitlement{Type: appconfig.EntitlementAudio},
		appconfig.Entitlement{Type: appconfig.EntitlementInput},
		appconfig.Entitlement{Type: appconfig.EntitlementUSB},
	)
	for _, dir := range []string{"/dev", "/dev/snd", "/dev/input", "/dev/bus/usb"} {
		mount := bindMountAt(t, spec, dir)
		if !slices.Contains(mount.Options, "ro") || slices.Contains(mount.Options, "rw") || slices.Contains(mount.Options, "nodev") {
			t.Errorf("%s options = %v, want a read-only directory with usable device nodes", dir, mount.Options)
		}
	}
	for _, major := range []int64{81, 116, 13, 189} {
		if access, ok := majorRuleAccess(spec, major); !ok || access != "rw" {
			t.Errorf("device major %d access = %q, want rw", major, access)
		}
	}
}
