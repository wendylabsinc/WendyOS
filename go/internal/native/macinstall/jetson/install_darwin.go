//go:build darwin && !ios

// Package jetson connects a confirmed Mac installation to the shared Jetson
// recovery engines. The app never launches a privileged worker.
package jetson

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/native/macinstall/diskaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/download"
	"github.com/wendylabsinc/wendy/go/internal/shared/fatconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/adb"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/bringup"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/flashengine"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/flashpack"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/t234"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/provision"
)

// Install erases and reinstalls the developer kit in an operator-confirmed
// plan. Never accept an arbitrary host disk or pick a replacement USB device.
func Install(ctx context.Context, job *onboarding.Job, cfg provision.Config, report func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validate(job); err != nil {
		return err
	}
	if report == nil {
		report = func(string) {}
	}
	// A fresh directory prevents an older extraction from bypassing the pinned
	// checksum. Only this private copy ever contains first-boot credentials.
	dir, err := os.MkdirTemp("", "wendy-recovery-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fp, err := prepare(ctx, dir, job.Plan, report)
	if err != nil {
		return err
	}
	image := fp.ConfigImage()
	if !fp.IsT234() {
		image = filepath.Join(fp.FlashWorkspaceDir(), "flash-images", "config-partition.fat32.img")
	}
	if cfg.Name != "" || len(cfg.Agent)+len(cfg.WiFi)+len(cfg.OwnerKeys)+len(cfg.Enrollment) > 0 {
		report("Preparing first-boot settings")
		if err := fatconfig.Write(ctx, image, cfg); err != nil {
			return err
		}
	}
	if fp.IsT234() {
		return orin(ctx, job, fp, dir, report)
	}
	return thor(ctx, job, fp, report)
}

func validate(job *onboarding.Job) error {
	if job == nil || job.Plan == nil || job.Target == nil || job.EraseAuthorizedAt == nil || job.EraseAuthorizedAt.IsZero() {
		return errors.New("missing confirmed recovery plan")
	}
	p, t := job.Plan, job.Target
	if p.Method != "usb-recovery" || p.DeviceType != job.Options.DeviceType ||
		job.Options.Drive != "" || job.Options.RootfsOnly || job.Options.Carrier != "developer-kit" ||
		t.Fingerprint == "" || t.USBPath == "" || t.ID != t.USBPath || !rcm.ValidChipID(t.USBECID) {
		return errors.New("incomplete or inconsistent recovery target")
	}
	sum, err := hex.DecodeString(p.ArtifactSHA256)
	if err != nil || len(sum) != sha256.Size || !strings.HasPrefix(p.ArtifactURL, "https://") ||
		!filepath.IsLocal(p.Version) || filepath.Base(p.Version) != p.Version || p.Version == "." {
		return errors.New("invalid recovery artifact")
	}
	d := rcm.RecoveryDevice{Product: t.USBProduct}
	if p.DeviceType == installjobs.ThorDeviceType && p.Storage == "" && d.IsThor() {
		return nil
	}
	if installjobs.IsT234RecoveryDevice(p.DeviceType) && installjobs.OrinRecoveryMatch(p.DeviceType)(d) &&
		(p.Storage == "nvme" || p.DeviceType == installjobs.OrinDeviceType && p.Storage == "emmc") {
		return nil
	}
	return errors.New("recovery board or storage does not match the selected release")
}

func prepare(ctx context.Context, dir string, p *onboarding.Plan, report func(string)) (*flashpack.Flashpack, error) {
	ref := flashpack.RecoveryRef{Device: p.DeviceType, Storage: p.Storage, Version: p.Version}
	path := flashpack.RecoveryTarballCachePath(dir, ref)
	thor := p.DeviceType == installjobs.ThorDeviceType
	if thor {
		path = flashpack.TarballCachePath(dir, p.Version)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	report("Downloading recovery image")
	err = download.Default().Download(ctx, p.ArtifactURL, f, 0, progress("Downloading", report))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	report("Verifying recovery image")
	if err := diskimage.VerifySHA256(path, p.ArtifactSHA256); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report("Extracting recovery image")
	if !thor {
		return flashpack.ResolveRecovery(dir, ref)
	}
	fp, err := flashpack.Resolve(dir, p.Version)
	if err != nil {
		return nil, err
	}
	if fp.IsT234() || fp.Manifest.WendyOSVersion != p.Version {
		return nil, errors.New("Thor flashpack does not match the confirmed release")
	}
	return fp, nil
}

func orin(ctx context.Context, j *onboarding.Job, fp *flashpack.Flashpack, dir string, report func(string)) error {
	stage, err := t234.PrepareRecovery(fp, fp.PartitionLayout(), fp.FlashImagesDir(), dir, j.Target.USBPath, io.Discard, report)
	if err != nil {
		return err
	}
	stage.UseAuthorizedDisks(diskaccess.Open)
	release, err := t234.SuppressDiskPrompts()
	if err != nil {
		return err
	}
	defer release()
	if err := installjobs.RecheckTarget(ctx, j); err != nil {
		return err
	}
	report("Booting Orin in recovery mode")
	d := rcm.RecoveryDevice{PathKey: j.Target.USBPath, Product: j.Target.USBProduct}
	if err := bringup.BootOrin(fp, d, j.Target.USBECID, io.Discard); err != nil {
		return err
	}
	return stage.Recover(ctx)
}

func thor(ctx context.Context, j *onboarding.Job, fp *flashpack.Flashpack, report func(string)) error {
	if err := installjobs.RecheckTarget(ctx, j); err != nil {
		return err
	}
	report("Booting Thor in recovery mode")
	if err := bringup.BootThor(fp, j.Target.USBPath, j.Target.USBECID, io.Discard); err != nil {
		return err
	}
	report("Waiting for Thor on the confirmed USB port")
	deadline := time.Now().Add(time.Minute)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := adb.OpenAt(j.Target.USBPath)
		if err == nil {
			defer d.Close()
			if err := ctx.Err(); err != nil {
				return err
			}
			report("Writing Thor partitions")
			return flashengine.RunThor(ctx, d, fp, filepath.Join(fp.FlashWorkspaceDir(), "flash-images"), io.Discard, progress("Writing", report))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Thor did not reconnect on the confirmed USB port. Check the cable and close any competing ADB server: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func progress(action string, report func(string)) func(int64, int64) {
	var next time.Time
	return func(done, total int64) {
		if time.Now().Before(next) && done != total {
			return
		}
		next = time.Now().Add(250 * time.Millisecond)
		if total > 0 {
			report(fmt.Sprintf("%s %.0f%%", action, 100*float64(done)/float64(total)))
		} else {
			report(fmt.Sprintf("%s %d MiB", action, done>>20))
		}
	}
}
