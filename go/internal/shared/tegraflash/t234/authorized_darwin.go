//go:build darwin && !ios

package t234

import (
	"context"
	"errors"
	"os"
	"strings"
)

// UseAuthorizedDisks runs the writer in-process with a host-authorized raw
// descriptor. Recheck the gadget on both sides of the authorization prompt,
// including every retry. A reused BSD disk number must never authorize a write.
func (s *Stage2) UseAuthorizedDisks(open func(context.Context, string) (*os.File, error)) {
	s.StrictPort = true
	s.authorizedDisks = true
	s.RunHelper = func(ctx context.Context, r HelperRequest, report func(int64, int64)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.Release || r.PollMedia {
			if s.Session == "" || s.PortPath == "" ||
				r.Release && (r.ReleasePort != s.PortPath || r.ReleaseSerial != s.Session) ||
				r.PollMedia && r.Session != s.Session {
				return errors.New("recovery USB session changed")
			}
			return RunHelperRequest(r, nil)
		}
		before, err := s.attachedDisk(r)
		if err != nil {
			return err
		}
		if r.Unmount {
			return unmountDiskContext(ctx, before)
		}
		if r.Eject || r.LegacyEject {
			return ejectDiskContext(ctx, before)
		}
		if report == nil {
			report = func(int64, int64) {}
		}
		return runWriter(ctx, r.Writer, func(path string) (*os.File, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if current, err := s.attachedDisk(r); err != nil || current != before {
				return nil, errors.New("recovery disk changed before authorization")
			}
			f, err := open(ctx, path)
			if err != nil {
				return nil, err
			}
			if current, err := s.attachedDisk(r); err != nil || current != before || ctx.Err() != nil {
				f.Close()
				return nil, errors.New("recovery disk changed or authorization cancelled")
			}
			return f, nil
		}, report)
	}
}

func (s *Stage2) attachedDisk(r HelperRequest) (UMSDisk, error) {
	// Only the initial flash-package identity read precedes session adoption.
	if s.PortPath == "" || s.Session == "" && r.Writer.DumpTo == "" {
		return UMSDisk{}, errors.New("missing recovery USB identity")
	}
	disks, err := scanUMSDisks()
	if err != nil {
		return UMSDisk{}, err
	}
	for _, disk := range disks {
		path := disk.RawPath
		control := r.Unmount || r.Eject || r.LegacyEject
		if control {
			path = disk.DevPath
		}
		if path == "" || path != r.Writer.Device || disk.PortPath != s.PortPath ||
			disk.Serial == "" || s.Session != "" && !strings.EqualFold(s.Session, disk.Serial) {
			continue
		}
		packageDisk := disk.Vendor == FlashpkgVendor
		rootDisk := s.Plan != nil && disk.Vendor == s.Plan.RootfsDevice
		if s.USBMode == USBModeSingle {
			rootDisk = disk.Vendor == RootfsLUNVendor
		}
		if packageDisk && !r.Writer.WritePlan || rootDisk && (control || r.Writer.WritePlan) {
			return disk, nil
		}
	}
	return UMSDisk{}, errors.New("expected recovery disk is no longer attached at the confirmed USB port")
}
