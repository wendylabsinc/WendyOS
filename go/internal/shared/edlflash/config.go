package edlflash

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/wendylabsinc/wendy/go/internal/shared/fatconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
	"github.com/wendylabsinc/wendy/go/provision"
)

const (
	// What wendyos-config-init.sh looks for to decide the partition already
	// holds a seed; any other label and it reformats on first boot.
	ConfigLabel = "config"

	// The partition an EDL flash factory-resets. The device's first-boot
	// initialiser recreates the filesystem once it finds none, so only the
	// head has to be cleared.
	DataLabel = "data"

	ConfigImageName = "wendy-config.img"
	zerosName       = "wendy-zeros.bin"
)

// WriteZeros writes the payload that blanks a filesystem, sized to
// the bound the flash plan enforces so the two cannot drift apart.
func WriteZeros(dir string) (string, error) {
	path := filepath.Join(dir, zerosName)
	if err := os.WriteFile(path, make([]byte, qdl.MaxBlankBytes), 0o600); err != nil {
		return "", fmt.Errorf("creating the blanking payload: %w", err)
	}
	return path, nil
}

// NewConfigFS creates and formats a bare FAT32 config image. The caller closes
// the returned disk, and that Close is the flush.
//
// Size and sector size both come from the descriptor: the payload must match the
// declared size exactly, and Linux refuses to mount a FAT whose logical sector
// size is under the device's.
func NewConfigFS(path string, size int64, sectorSize int64) (*disk.Disk, filesystem.FileSystem, error) {
	d, err := diskfs.Create(path, size, diskfs.SectorSize(sectorSize))
	if err != nil {
		return nil, nil, fmt.Errorf("creating config image: %w", err)
	}
	fs, err := d.CreateFilesystem(disk.FilesystemSpec{
		Partition:   0, // no partition table: the image IS the partition
		FSType:      filesystem.TypeFat32,
		VolumeLabel: ConfigLabel,
	})
	if err != nil {
		_ = d.Close()
		return nil, nil, fmt.Errorf("formatting config image: %w", err)
	}
	return d, fs, nil
}

// Seed builds and attaches a complete first-boot image. A provisioning
// failure must abort the installation unless the caller explicitly chooses
// to blank an optional config partition instead.
func Seed(ctx context.Context, dir string, plan *qdl.FlashPlan, cfg provision.Config) error {
	image, err := buildImage(ctx, dir, plan, cfg)
	if err != nil {
		return err
	}
	return plan.Seed(ConfigLabel, image)
}

// buildImage writes a seeded config-partition image into dir and
// returns its path. The Dragonwing bundle ships no config image to inject into —
// its descriptor declares the partition with an empty filename — so unlike Thor
// and Orin the host has to make one.
func buildImage(ctx context.Context, dir string, plan *qdl.FlashPlan, cfg provision.Config) (string, error) {
	declared, err := plan.Declared(ConfigLabel)
	if err != nil {
		return "", err
	}
	if declared.SizeKB <= 0 {
		return "", fmt.Errorf("the flash descriptor declares no size for partition %q", ConfigLabel)
	}
	path := filepath.Join(dir, ConfigImageName)
	d, fs, err := NewConfigFS(path, int64(declared.SizeKB*1024), int64(declared.SectorSize))
	if err != nil {
		return "", err
	}
	if err := provision.Write(ctx, fatconfig.Target{FS: fs}, cfg, time.Now()); err != nil {
		_ = d.Close()
		return "", err
	}
	if err := d.Close(); err != nil {
		return "", fmt.Errorf("finishing config image: %w", err)
	}
	return path, nil
}
