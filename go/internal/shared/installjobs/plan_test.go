//go:build darwin || linux || windows

package installjobs

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/osimage"
)

func emptyCatalog(context.Context, int) (*osimage.Catalog, error) { return &osimage.Catalog{}, nil }

func TestInstallPlanRoutesAndValidatesBeforeWriting(t *testing.T) {
	const release = "test-release"
	recovery := osimage.Version{InstallMode: "recovery", NVMEFlashpackPath: "recovery.tar.zst", NVMEFlashpackChecksum: "sha", NVMEFlashpackSizeBytes: 100, NVMERootfsOnlyPath: "rootfs.img", NVMERootfsOnlySizeBytes: 1024}
	for _, tc := range []struct {
		name            string
		opts            onboarding.Options
		artifact        osimage.Version
		method, wantErr string
	}{
		{name: "new Pi needs a target", opts: onboarding.Options{DeviceType: "raspberry-pi-5"}, artifact: osimage.Version{Path: "pi.img", SizeBytes: 1024}, method: "removable-media"},
		{name: "explicit Pi drive", opts: onboarding.Options{DeviceType: "raspberry-pi-5", Drive: "/dev/test-disk"}, artifact: osimage.Version{Path: "pi.img", SizeBytes: 1024}, method: "removable-media"},
		{name: "missing disk", opts: onboarding.Options{DeviceType: "raspberry-pi-5", Drive: "/dev/stale"}, artifact: osimage.Version{Path: "pi.img", SizeBytes: 1024}, wantErr: "relist drives"},
		{name: "undersized disk", opts: onboarding.Options{DeviceType: "raspberry-pi-5", Drive: "/dev/test-disk"}, artifact: osimage.Version{Path: "pi.img", SizeBytes: 8192}, wantErr: "too small"},
		{name: "new Orange Pi needs a target", opts: onboarding.Options{DeviceType: "orange-pi-5-pro"}, artifact: osimage.Version{Path: "opi.wic", SizeBytes: 1024}, method: "removable-media"},
		{name: "unplanned board", opts: onboarding.Options{DeviceType: "future-board"}, wantErr: "does not yet cover"},
		{name: "Orin defaults to recovery", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "developer-kit"}, artifact: recovery, method: "usb-recovery"},
		{name: "Orin rootfs explicit", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "developer-kit", RootfsOnly: true, Drive: "/dev/test-disk"}, artifact: recovery, method: "rootfs-only"},
		{name: "no generic custom carrier image", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "custom"}, wantErr: "vendor"},
		{name: "no assumed carrier", opts: onboarding.Options{DeviceType: OrinNanoDeviceType}, wantErr: "carrier"},
		{name: "no raw drive in recovery", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "developer-kit", Drive: "/dev/test-disk"}, artifact: recovery, wantErr: "not a host drive"},
		{name: "old Orin cannot silently downgrade mode", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "developer-kit"}, artifact: osimage.Version{Path: "legacy.img"}, wantErr: "no full recovery"},
		{name: "AGX storage required", opts: onboarding.Options{DeviceType: OrinDeviceType, Carrier: "developer-kit"}, artifact: recovery, wantErr: "choose nvme or emmc"},
		{name: "Nano cannot choose emmc", opts: onboarding.Options{DeviceType: OrinNanoDeviceType, Carrier: "developer-kit", Storage: "emmc"}, artifact: recovery, wantErr: "unsupported recovery storage"},
		{name: "G1 cannot request a flash", opts: onboarding.Options{DeviceType: "unitree-g1", Drive: "/dev/test-disk"}, wantErr: "agent installation"},
		{name: "unknown image mode", opts: onboarding.Options{DeviceType: "raspberry-pi-5"}, artifact: osimage.Version{InstallMode: "future"}, wantErr: "cannot perform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve := func(device, version string, nightly bool, pr int) (*osimage.Manifest, string, error) {
				return &osimage.Manifest{Versions: map[string]osimage.Version{release: tc.artifact}}, release, nil
			}
			drives := func() ([]onboarding.Drive, error) {
				return []onboarding.Drive{{ID: "/dev/test-disk", Name: "Test SD", Capacity: 4096, Removable: true}}, nil
			}
			p, err := buildInstallPlan(context.Background(), tc.opts, resolve, drives, emptyCatalog)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Method != tc.method || p.Version != release {
				t.Fatalf("unexpected plan: %+v", p)
			}
			if p.Method != "usb-recovery" && tc.opts.Drive == "" {
				if len(p.Command) != 0 {
					t.Fatal("plan supplied a write command without a target")
				}
			} else {
				command := strings.Join(p.Command, " ")
				if !strings.Contains(command, "--version "+release) || strings.Contains(command, "--force") {
					t.Fatalf("command not pinned or bypasses confirmations: %s", command)
				}
			}
		})
	}
}

func TestG1PlanNeverFetchesAnOSImageOrListsDrives(t *testing.T) {
	p, err := buildInstallPlan(context.Background(), onboarding.Options{DeviceType: "unitree-g1"}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != "agent" || len(p.Command) != 0 || p.ArtifactURL != "" {
		t.Fatalf("unsafe G1 plan: %+v", p)
	}
}

func TestOrangePi5ProInstallPlan(t *testing.T) {
	const release = "test-release"
	resolve := func(device, version string, nightly bool, pr int) (*osimage.Manifest, string, error) {
		return &osimage.Manifest{Versions: map[string]osimage.Version{release: {Path: "opi.wic", SizeBytes: 1024}}}, release, nil
	}
	drives := func() ([]onboarding.Drive, error) {
		return []onboarding.Drive{{ID: "/dev/test-disk", Name: "Test SD", Capacity: 4096, Removable: true}}, nil
	}
	p, err := buildInstallPlan(context.Background(), onboarding.Options{DeviceType: "orange-pi-5-pro", Drive: "/dev/test-disk"}, resolve, drives, emptyCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != "removable-media" || p.Storage != "sd" {
		t.Errorf("method %q, storage %q; want removable-media on sd", p.Method, p.Storage)
	}
	if !strings.HasSuffix(p.Documentation, "/installation/wendyos-orange-pi-5-pro") {
		t.Errorf("documentation = %q, want the Orange Pi guide", p.Documentation)
	}
	want := []string{"wendy", "install", "--device-type", "orange-pi-5-pro", "--version", release, "--storage", "sd", "--drive", "/dev/test-disk"}
	if !slices.Equal(p.Command, want) {
		t.Errorf("command = %q, want %q", p.Command, want)
	}
	if _, err := buildInstallPlan(context.Background(), onboarding.Options{DeviceType: "orange-pi-5-pro", Carrier: "developer-kit"}, resolve, drives, emptyCatalog); err == nil {
		t.Error("a Jetson carrier was accepted for the Orange Pi")
	}
}
