package cdi

import (
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

const (
	driverLibrary = "/usr/lib/libcuda.so.1"
	systemBusDir  = "/run/dbus"
	sessionDir    = "/run/user/1000/pipewire"
)

// A vendor's device list names driver files. One that also names the host's
// message bus would hand every gpu app the system bus, as root, past the
// filtered proxy the bluetooth entitlement exists to provide.
func TestApplyCDIDevice_NeverMountsTheHostBus(t *testing.T) {
	spec := oci.DefaultSpec("rootfs", nil)
	listed := vendorSpec(CDIContainerEdits{Mounts: []CDIMount{
		vendorMount(driverLibrary),
		vendorMount(systemBusDir),
		vendorMount(sessionDir),
	}})
	if err := ApplyCDIDevice(spec, listed, "all"); err != nil {
		t.Fatal(err)
	}

	got := destinations(spec)
	for _, bus := range []string{systemBusDir, sessionDir} {
		if slices.Contains(got, bus) {
			t.Errorf("%s was mounted into the container", bus)
		}
	}
	if !slices.Contains(got, driverLibrary) {
		t.Errorf("driver library was not mounted; mounts = %v", got)
	}
}

// A container made by an agent that still mounted the bus sheds it at its next
// start, without a redeploy.
func TestRefreshAppliedEdits_DropsAHostBusMountAnEarlierAgentApplied(t *testing.T) {
	listed := CDIContainerEdits{Mounts: []CDIMount{vendorMount(driverLibrary), vendorMount(systemBusDir)}}
	spec := oci.DefaultSpec("rootfs", nil)
	spec.Mounts = append(spec.Mounts, ociMounts(listed.Mounts)...)
	recordAppliedEdits(spec, &listed, len(spec.Process.Env))

	got, err := RefreshAppliedEdits(spec, vendorSpec(listed), "all")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(destinations(spec), systemBusDir) {
		t.Fatalf("stored spec still mounts %s after a refresh (changed=%v)", systemBusDir, got.Changed)
	}
	if !got.Changed || got.MountsRemoved != 1 {
		t.Errorf("refresh = %+v; want one mount removed and the spec persisted", got)
	}
	if !slices.Contains(destinations(spec), driverLibrary) {
		t.Errorf("driver library was dropped with the bus; mounts = %v", destinations(spec))
	}
}

// The CSV fallback reads the same lists on boards without a CDI spec.
func TestLoadL4TCSVEntries_SkipsTheHostBus(t *testing.T) {
	dir := useCSVDir(t, "lib, "+driverLibrary+"\ndir, "+systemBusDir+"\ndir, "+sessionDir+"\ndev, /dev/nvmap\n")
	entries, err := loadL4TCSVEntries(dir)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range entries {
		paths = append(paths, e.path)
	}
	if want := []string{driverLibrary, "/dev/nvmap"}; !slices.Equal(paths, want) {
		t.Fatalf("entries = %v; want %v", paths, want)
	}
}
