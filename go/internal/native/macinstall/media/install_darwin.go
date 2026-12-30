//go:build darwin && !ios

// Package media connects the shared installer to macOS removable drives.
package media

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/download"
	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/mediawrite"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"github.com/wendylabsinc/wendy/go/provision"
)

var wholeDisk = regexp.MustCompile("^/dev/disk[1-9][0-9]*$")

func validate(j *onboarding.Job) error {
	if j == nil || j.Plan == nil || j.Plan.Target == nil || j.Target == nil || j.EraseAuthorizedAt == nil || j.WriteStartedAt != nil {
		return errors.New("missing or already used erase authorization")
	}
	p, t := j.Plan, j.Target
	if (p.Method != "removable-media" && p.Method != "rootfs-only") || !wholeDisk.MatchString(t.ID) ||
		!t.Removable || t.Capacity <= 0 || t.Identity == "" || t.Fingerprint == "" ||
		*p.Target != (onboarding.Drive{ID: t.ID, Name: t.Name, Removable: true, Capacity: t.Capacity}) {
		return errors.New("expected an approved whole removable drive")
	}
	u, err := url.Parse(p.ArtifactURL)
	hash, hashErr := hex.DecodeString(p.ArtifactSHA256)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || hashErr != nil || len(hash) != 32 || p.Version == "" {
		return errors.New("a pinned release with an HTTPS image and SHA-256 digest is required")
	}
	return nil
}

// Install consumes a reviewed job under the host installation lock. Worker
// verifies the pinned artifact and measures its expanded size before unmount.
func (attachment Attachment) Install(ctx context.Context, job *onboarding.Job, cfg provision.Config, report func(string)) error {
	if err := validate(job); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if report == nil {
		report = func(string) {}
	}
	raw := strings.Replace(job.Target.ID, "/dev/disk", "/dev/rdisk", 1)
	if err := attachment.Check(job.Target.ID); err != nil {
		return err
	}
	original := attachment.node
	worker := installjobs.Worker{
		Download: func(url, _ string) (string, error) {
			return fetch(ctx, url, job.Target.Capacity, report)
		},
		Verifying: func() { report("Verifying image and checking expanded size") },
		Drives:    func() ([]hostmedia.Drive, error) { return hostmedia.External(io.Discard) },
		Write: func(s *diskimage.Stream, d hostmedia.Drive) error {
			if !d.IsRemovable || d.RawPath != raw || d.SizeBytes != job.Target.Capacity || d.Name != job.Target.Name {
				return errors.New("the selected drive changed during download")
			}
			var f *os.File
			installer := mediawrite.Installer{
				Capacity: d.SizeBytes,
				Check: func(layout *mediawrite.GPT) error {
					if s.UncompressedSize%512 != 0 || (layout != nil && layout.SectorSize != 512) {
						return errors.New("expected an image with 512-byte logical sectors")
					}
					return nil
				},
				Prepare: func() error {
					report("Preparing drive for macOS authorization")
					var err error
					f, err = authorize(ctx, job, d, original)
					return err
				},
				Write: func(a mediawrite.Attempt) error {
					now := time.Now()
					job.WriteStartedAt = &now
					if err := writeImage(ctx, f, a, d.SizeBytes, report); err != nil {
						return fmt.Errorf("image write incomplete, do not boot this drive: %w", err)
					}
					if cfg.Name != "" || len(cfg.WiFi)+len(cfg.Agent)+len(cfg.Enrollment)+len(cfg.OwnerKeys) > 0 {
						report("Writing first-boot configuration")
						if err := configure(ctx, f, a.Size, cfg); err != nil {
							return &onboarding.ProvisioningError{Err: err}
						}
					}
					return nil
				},
			}
			_, err := installer.Install(ctx, mediawrite.Source{Stream: s})
			if f == nil {
				return err
			}
			closeErr := f.Close()
			// Release after a completed image even if first-boot setup failed.
			// A partial image or an uncertain target must never be called ready.
			var configErr *onboarding.ProvisioningError
			if err != nil && !errors.As(err, &configErr) {
				return errors.Join(err, closeErr)
			}
			report("Ejecting drive")
			if closeErr == nil {
				closeErr = sameNode(raw, original)
			}
			if closeErr == nil {
				closeErr = diskutil(context.WithoutCancel(ctx), "eject", d.DevicePath)
			}
			if configErr != nil {
				return errors.Join(configErr, closeErr)
			}
			if closeErr != nil {
				return &onboarding.ProvisioningError{Err: closeErr, Configured: true}
			}
			return nil
		},
	}
	return worker.Execute(ctx, job, func(string, bool) error { return ctx.Err() })
}

func progress(report func(string), phase string) func(int64, int64) {
	report(phase)
	last := int64(-1)
	return func(n, total int64) {
		if total <= 0 {
			return
		}
		pct := int64(100 * float64(n) / float64(total))
		if pct != last {
			report(fmt.Sprintf("%s %d%%", phase, pct))
			last = pct
		}
	}
}

func fetch(ctx context.Context, url string, capacity int64, report func(string)) (string, error) {
	f, err := os.CreateTemp("", "wendy-image-*")
	if err != nil {
		return "", err
	}
	// Allow for container overhead while keeping an unknown-length response bounded.
	limit := capacity + (64 << 20)
	if space, ok := diskimage.AvailableBytes(f.Name()); ok {
		limit = min(limit, space)
	}
	if limit <= 0 {
		err = errors.New("insufficient temporary storage for the image")
	} else {
		err = download.Default().Download(ctx, url, f, limit, progress(report, "Downloading image"))
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("downloading image: %w", err)
	}
	return f.Name(), nil
}

func writeImage(ctx context.Context, f *os.File, a mediawrite.Attempt, capacity int64, report func(string)) error {
	if a.Size <= 0 || a.Size > capacity || a.Size%512 != 0 || a.Reader == nil {
		return errors.New("invalid disk image size or stream")
	}
	if err := copySectors(ctx, f, a.Reader, a.Size, progress(report, "Writing image")); err != nil {
		return err
	}
	if a.Fit.RelocateGPT {
		report("Adjusting partition table")
		if err := mediawrite.RelocateGPT(f, capacity); err != nil {
			return err
		}
	}
	return syncDisk(f)
}

func syncDisk(f *os.File) error {
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.ENOTTY) {
		return err
	}
	return nil
}

// The decoder can return arbitrarily small reads. Raw disks require aligned
// writes. Also read through EOF to catch a bad archive trailer or extra bytes.
func copySectors(ctx context.Context, dst io.WriterAt, src io.Reader, size int64, update func(int64, int64)) error {
	if size <= 0 || size%512 != 0 {
		return errors.New("expected whole 512-byte sectors")
	}
	buf := make([]byte, min(4<<20, size))
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf[:min(int64(len(buf)), size-off)]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := dst.WriteAt(chunk, off)
		if err != nil {
			return err
		}
		if n != len(chunk) {
			return io.ErrShortWrite
		}
		off += int64(n)
		if update != nil {
			update(off, size)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := io.ReadFull(src, buf[:1]); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("image exceeds its measured length")
	}
	return nil
}
