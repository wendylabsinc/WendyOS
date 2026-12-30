//go:build darwin && !ios

package jetson

import (
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func TestConfirmedRecovery(t *testing.T) {
	now := time.Now()
	job := func() *onboarding.Job {
		return &onboarding.Job{
			Options:           onboarding.Options{DeviceType: installjobs.OrinNanoDeviceType, Carrier: "developer-kit"},
			Plan:              &onboarding.Plan{DeviceType: installjobs.OrinNanoDeviceType, Method: "usb-recovery", Storage: "nvme", Version: "1.2.3", ArtifactURL: "https://example.invalid/recovery", ArtifactSHA256: strings.Repeat("ab", 32)},
			Target:            &onboarding.Target{ID: "1-2", USBPath: "1-2", USBProduct: rcm.ProductOrinNano8, USBECID: "abcd", Fingerprint: "confirmed"},
			EraseAuthorizedAt: &now,
		}
	}
	if err := validate(job()); err != nil {
		t.Fatal(err)
	}
	j := job()
	j.Options.DeviceType, j.Plan.DeviceType, j.Plan.Storage, j.Target.USBProduct = installjobs.ThorDeviceType, installjobs.ThorDeviceType, "", rcm.ProductThor
	if err := validate(j); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*onboarding.Job){
		"missing confirmation": func(j *onboarding.Job) { j.EraseAuthorizedAt = nil },
		"unverified chip":      func(j *onboarding.Job) { j.Target.USBECID = "" },
		"different USB path":   func(j *onboarding.Job) { j.Target.USBPath = "3-4" },
		"different board":      func(j *onboarding.Job) { j.Target.USBProduct = rcm.ProductOrinAGX64 },
		"wrong storage":        func(j *onboarding.Job) { j.Plan.Storage = "emmc" },
		"missing checksum":     func(j *onboarding.Job) { j.Plan.ArtifactSHA256 = "" },
		"path escape":          func(j *onboarding.Job) { j.Plan.Version = "../../../image" },
		"host drive":           func(j *onboarding.Job) { j.Options.Drive = "/dev/disk1" },
		"rootfs only":          func(j *onboarding.Job) { j.Options.RootfsOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			j := job()
			mutate(j)
			if err := validate(j); err == nil {
				t.Fatal("unsafe recovery plan accepted")
			}
		})
	}
}
