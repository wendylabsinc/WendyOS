//go:build darwin || linux || windows

package installjobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// Worker binds the operations of a trusted installer for one authorized job.
// Download must return a temporary file owned by the worker. Verifying is an
// optional progress notification. Write and Provision receive the freshly
// identified drive. Write must recheck the authorized target after opening
// it and use that handle for the copy. Provision may be nil for an image-only
// installation.
//
// The recovery adapters own their hardware-specific write boundaries. Each
// must call RecheckTarget after preparing its workspace and before recovery
// boot, and record a write checkpoint before modifying persistent storage.
type Worker struct {
	Download   func(url, version string) (string, error)
	Verifying  func()
	Drives     func() ([]hostmedia.Drive, error)
	Write      func(*diskimage.Stream, hostmedia.Drive) error
	Provision  func(hostmedia.Drive) error
	Thor, Orin func(cache string) error
}

// Execute runs within JobStore.Run, after the host has checked privileges.
// It neither launches a worker nor grants permission to erase a target.
func (w Worker) Execute(ctx context.Context, j *onboarding.Job, checkpoint onboarding.Checkpoint) error {
	return w.execute(ctx, j, checkpoint, diskimage.CacheDir, Probe)
}

type probeTarget func(context.Context, *onboarding.Job) (*onboarding.Target, error)

func (w Worker) execute(ctx context.Context, j *onboarding.Job, checkpoint onboarding.Checkpoint, cacheDir func() (string, error), probe probeTarget) error {
	if j == nil || j.Plan == nil || j.Target == nil || checkpoint == nil {
		return fmt.Errorf("incomplete installation job")
	}
	if j.Plan.Method != "usb-recovery" {
		return w.media(ctx, j, checkpoint, probe)
	}
	recoverDevice := w.Orin
	if j.Options.DeviceType == ThorDeviceType {
		recoverDevice = w.Thor
	}
	if recoverDevice == nil {
		return fmt.Errorf("recovery installer unavailable")
	}
	cacheBase, err := cacheDir()
	if err != nil {
		return err
	}
	// A per-job cache cannot reuse an older extracted tree whose checksum was
	// never recorded. The artifact URL and hash were pinned when the job began.
	cache := filepath.Join(cacheBase, "install-jobs", j.ID)
	if err := os.MkdirAll(cache, 0700); err != nil {
		return err
	}
	if err := checkpoint("download_and_verify", false); err != nil {
		return err
	}
	return recoverDevice(cache)
}

// RecheckTarget refuses to proceed if the currently attached target differs
// from the one identified when the user authorized the erase.
func RecheckTarget(ctx context.Context, j *onboarding.Job) error {
	return recheckTarget(ctx, j, Probe)
}

func recheckTarget(ctx context.Context, j *onboarding.Job, probe probeTarget) error {
	t, err := probe(ctx, j)
	if err != nil {
		return err
	}
	if j.Target == nil || j.Target.Fingerprint == "" || t == nil || t.Fingerprint != j.Target.Fingerprint {
		return fmt.Errorf("target identity changed since erase authorization; no write was started")
	}
	return nil
}

func (w Worker) media(ctx context.Context, j *onboarding.Job, checkpoint onboarding.Checkpoint, probe probeTarget) error {
	if j.Plan.Target == nil || w.Download == nil || w.Drives == nil || w.Write == nil {
		return fmt.Errorf("incomplete media installation job")
	}
	if err := checkpoint("download_and_verify", false); err != nil {
		return err
	}
	path, err := w.Download(j.Plan.ArtifactURL, j.Plan.Version)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	if w.Verifying != nil {
		w.Verifying()
	}
	if err := diskimage.VerifySHA256(path, j.Plan.ArtifactSHA256); err != nil {
		return err
	}
	stream, err := diskimage.OpenMeasured(ctx, path, j.Plan.Target.Capacity)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := recheckTarget(ctx, j, probe); err != nil {
		return err
	}
	drives, err := w.Drives()
	if err != nil {
		return err
	}
	for _, target := range drives {
		if target.DevicePath != j.Target.ID {
			continue
		}
		if target.SizeBytes <= 0 || stream.UncompressedSize <= 0 || stream.UncompressedSize > target.SizeBytes {
			return fmt.Errorf("image size is unknown or exceeds the target capacity")
		}
		observed := onboarding.Drive{ID: target.DevicePath, Name: target.Name, Capacity: target.SizeBytes, Removable: target.IsRemovable}
		if observed != *j.Plan.Target {
			return fmt.Errorf("target identity changed during drive enumeration; no write was started")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := recheckTarget(ctx, j, probe); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkpoint("writing_media", true); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.Write(stream, target); err != nil {
			return err
		}
		if w.Provision != nil {
			return w.Provision(target)
		}
		return nil
	}
	return fmt.Errorf("target media disappeared before writing")
}
