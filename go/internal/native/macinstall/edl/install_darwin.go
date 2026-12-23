//go:build darwin && !ios

// Package edl installs a verified release onto a single, reviewed Qualcomm
// recovery device. A plan holds no open USB handle while awaiting approval.
package edl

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

	"github.com/wendylabsinc/wendy/go/internal/shared/archive"
	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/download"
	"github.com/wendylabsinc/wendy/go/internal/shared/edlflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
	"github.com/wendylabsinc/wendy/go/osimage"
	"github.com/wendylabsinc/wendy/go/provision"
)

// Installation exposes the release and USB identity for confirmation. Install
// uses the private snapshot even if a caller edits the presentation fields.
type Installation struct {
	Version, Target, Identity string
	DownloadBytes             int64

	board  edlflash.Board
	device qdl.DeviceInfo
	bundle osimage.EDLBundle
}

func singleDevice(devices []qdl.DeviceInfo) (qdl.DeviceInfo, error) {
	if len(devices) != 1 {
		return qdl.DeviceInfo{}, fmt.Errorf("connect exactly one board in EDL mode, found %d", len(devices))
	}
	d := devices[0]
	if strings.TrimSpace(d.Serial) == "" {
		return qdl.DeviceInfo{}, errors.New("cannot verify this EDL device without a USB serial number")
	}
	return d, nil
}

// Plan resolves a specific release and pins the only visible EDL device.
// Reading the chip ID here would consume the Sahara handshake needed later.
func Plan(ctx context.Context, board, version string) (*Installation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := edlflash.Lookup(board)
	if err != nil {
		return nil, err
	}
	devices, err := qdl.ListStrict()
	if err != nil {
		return nil, err
	}
	dev, err := singleDevice(devices)
	if err != nil {
		return nil, err
	}
	dm, version, err := osimage.ResolveVersion(ctx, board, version, false, 0)
	if err != nil {
		return nil, err
	}
	bundle, err := osimage.ResolveEDLBundle(dm, board, version)
	if err != nil {
		return nil, err
	}
	if sum, err := hex.DecodeString(bundle.Checksum); err != nil || len(sum) != sha256.Size {
		return nil, errors.New("the EDL bundle has no valid SHA-256 checksum")
	}
	storage := "UFS"
	if b.Storage == qdl.StorageEMMC {
		storage = "eMMC"
	}
	return &Installation{
		Version:       version,
		Target:        dev.String(),
		Identity:      fmt.Sprintf("Erase internal %s storage, including boot firmware and data. The chip ID will be checked before writing.", storage),
		DownloadBytes: bundle.SizeBytes,
		board:         b, device: dev, bundle: *bundle,
	}, nil
}

// Install downloads and prepares the reviewed release before claiming USB.
// No storage is touched if any seed, target, or chip check fails.
func (p *Installation) Install(ctx context.Context, cfg provision.Config, report func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p == nil || p.bundle.SizeBytes <= 0 || p.device.Serial == "" {
		return errors.New("review the EDL installation before writing")
	}
	if report == nil {
		report = func(string) {}
	}
	dir, err := os.MkdirTemp("", "wendy-edl-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if free, ok := diskimage.AvailableBytes(dir); ok && free/(1+p.board.ExtractedFactor) < p.bundle.SizeBytes {
		return fmt.Errorf("insufficient temporary space for the EDL bundle (about %.1f GB required)", float64(p.bundle.SizeBytes)*float64(1+p.board.ExtractedFactor)/1e9)
	}
	bundleDir, err := prepareBundle(ctx, dir, p.bundle, report)
	if err != nil {
		return err
	}
	report("Preparing first-boot configuration")
	flash, err := qdl.LoadFlashPlan(bundleDir)
	if err != nil {
		return err
	}
	if err := edlflash.Seed(ctx, dir, flash, cfg); err != nil {
		return err
	}
	zeros, err := edlflash.WriteZeros(dir)
	if err != nil {
		return err
	}
	if err := flash.Blank(edlflash.DataLabel, zeros); err != nil {
		return err
	}
	prog, err := os.ReadFile(filepath.Join(flash.Dir, edlflash.Programmer))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report("Verifying the connected board")
	conn, err := qdl.OpenOnly(p.device)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	// A successful chip read leaves this handle ready for image transfer.
	chip, err := qdl.ReadChipID(conn)
	if err != nil {
		return fmt.Errorf("cannot verify the EDL chip ID: %w", err)
	}
	if err := verifyChip(p.board, chip); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	session, err := edlflash.Start(conn, prog, p.board.Storage, nil, report)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report("Writing partitions")
	err = edlflash.Program(ctx, flash, session, io.Discard, report, func(label string) func(int64, int64) {
		report("Writing " + label)
		return percentage("Writing "+label, report)
	})
	if err != nil {
		return fmt.Errorf("the board may be partially written. Re-enter EDL and retry the full installation: %w", err)
	}
	return nil
}

func verifyChip(board edlflash.Board, chip qdl.ChipID) error {
	if chip.MsmID == 0 || chip.MsmID != board.MSMID {
		return fmt.Errorf("chip ID %#x does not match %s. Nothing was written", chip.MsmID, board.DeviceType)
	}
	return nil
}

func percentage(stage string, report func(string)) func(int64, int64) {
	last := int64(0)
	return func(done, total int64) {
		if total <= 0 {
			return
		}
		// USB partition writes need a final acknowledgement after the last chunk.
		if n := min(done*100/total, 99); n > last {
			last = n
			report(fmt.Sprintf("%s · %d%%", stage, n))
		}
	}
}

func prepareBundle(ctx context.Context, dir string, bundle osimage.EDLBundle, report func(string)) (string, error) {
	path := filepath.Join(dir, "bundle.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	report("Downloading flash bundle")
	err = download.Default().Download(ctx, bundle.URL, f, bundle.SizeBytes, percentage("Downloading flash bundle", report))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("downloading EDL bundle: %w", err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if stat.Size() != bundle.SizeBytes {
		return "", errors.New("EDL download size does not match the manifest")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	report("Verifying flash bundle")
	if err := diskimage.VerifySHA256(path, bundle.Checksum); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	report("Extracting flash bundle")
	dest := filepath.Join(dir, "extracted")
	if err := archive.ExtractTarGz(path, dest); err != nil {
		return "", fmt.Errorf("extracting EDL bundle: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return qdl.ResolveBundleDir(dest)
}
