//go:build darwin || linux || windows

package commands

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/onboarding"
	"github.com/wendylabsinc/wendy/go/internal/cli/tegraflash/rcm"
)

func TestUnitreeModuleErrorNamesTheUnsupportedModule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		devs    []rcm.RecoveryDevice
		wantErr string
	}{
		{name: "nothing in recovery yet"},
		{name: "supported module", devs: []rcm.RecoveryDevice{{Product: rcm.ProductOrinNX16}}},
		{name: "supported module next to another", devs: []rcm.RecoveryDevice{{Product: rcm.ProductOrinNano8}, {Product: rcm.ProductOrinNX16}}},
		{name: "Orin NX 8 GB", devs: []rcm.RecoveryDevice{{Product: rcm.ProductOrinNX8}}, wantErr: "Orin NX 8GB (USB 0x7423)"},
		{name: "Orin Nano", devs: []rcm.RecoveryDevice{{Product: rcm.ProductOrinNano8}}, wantErr: "Orin Nano 8GB"},
		{name: "Thor is not an Orin", devs: []rcm.RecoveryDevice{{Product: rcm.ProductThor}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := unitreeModuleError(go2DeviceType, tc.devs)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "Orin NX 16 GB module only") {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestInstallJobReportsAnUnsupportedGo2Module(t *testing.T) {
	previous := scanInstallJobRecoveryDevices
	t.Cleanup(func() { scanInstallJobRecoveryDevices = previous })
	scanInstallJobRecoveryDevices = func() ([]rcm.RecoveryDevice, error) {
		return []rcm.RecoveryDevice{{Product: rcm.ProductOrinNX8, PathKey: "1-2"}}, nil
	}
	j := &onboarding.Job{
		Options: onboarding.Options{DeviceType: go2DeviceType, Carrier: "go2-edu"},
		Plan:    &onboarding.Plan{DeviceType: go2DeviceType, Method: "usb-recovery"},
	}
	if _, err := probeInstallJobTarget(context.Background(), j); err == nil || !strings.Contains(err.Error(), "Orin NX 8GB") {
		t.Fatalf("probe error = %v, want the unsupported module named", err)
	}
}
