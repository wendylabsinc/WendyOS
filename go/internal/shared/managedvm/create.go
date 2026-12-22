package managedvm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// DiskSpace reports available bytes or false for an indeterminate volume.
type DiskSpace func(string) (int64, bool)

// ImageResolver locates a published image, returning a path, release and cleanup callback.
type ImageResolver func(context.Context, vm.Arch, string) (string, string, func(), error)

// Creator provisions ordinary, robot and Lite guests through a single store.
type Creator struct {
	Lite        func(context.Context, *vm.Store, simulator.CreateOptions) (*simulator.Info, error)
	Resolve     ImageResolver
	Space       DiskSpace
	DefaultArch func() vm.Arch
}

// LocalCreator uses installed Lite support and the stable WendyOS image catalog.
func LocalCreator(lite func(context.Context, *vm.Store, simulator.CreateOptions) (*simulator.Info, error)) Creator {
	return Creator{Lite: lite, Resolve: FetchImage, Space: diskimage.AvailableBytes, DefaultArch: vm.DefaultArch}
}

// Create validates the request and records the pinned profile alongside the disk.
func (c Creator) Create(ctx context.Context, store *vm.Store, opts simulator.CreateOptions) (*simulator.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := store.CheckCreatable(opts.Name); err != nil {
		return nil, err
	}
	if vm.IsLiteProfile(opts.Profile) {
		return c.Lite(ctx, store, opts)
	}
	arch, err := CreateArch(opts.Arch, opts.Image, runtime.GOOS, c.DefaultArch())
	if err != nil {
		return nil, err
	}
	diskBytes, err := DiskBytes(opts.DiskGiB)
	if err != nil {
		return nil, err
	}
	var profile *vm.RobotProfile
	if opts.Profile != "generic" {
		runtime, err := RuntimeForKind(opts.Profile)
		if err != nil {
			return nil, err
		}
		p, err := vm.NewRobotProfile(opts.Profile, runtime.SourceDigest(), runtime.PolicyBundle)
		if err != nil {
			return nil, err
		}
		profile = &p
	}
	path, version, source := opts.Image, "", "local"
	if path == "" {
		var cleanup func()
		var err error
		path, version, cleanup, err = c.Resolve(ctx, arch, opts.Version)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		source = "release"
	}
	meta := vm.Meta{Arch: arch, ImageVersion: version, ImageSource: source}
	if err := c.Space.CreateDisk(ctx, store, opts.Name, path, diskBytes, meta, profile); err != nil {
		return nil, err
	}
	return simulator.Inspect(store, opts.Name)
}

// CreateDisk streams the image and optional robot profile into one cancellable
// store operation. Cancellation or a profile write failure removes partial disks.
func (d DiskSpace) CreateDisk(ctx context.Context, store *vm.Store, name, path string, diskBytes int64, meta vm.Meta, profile *vm.RobotProfile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stat, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || stat.Size() == 0 {
		return fmt.Errorf("image must be a nonempty regular file")
	}
	stream, err := diskimage.Open(path)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := d.Check(store.DiskPath(name), stream.UncompressedSize); err != nil {
		return err
	}

	if err := store.CreateFromWithRobotProfileContext(ctx, name, stream, stream.UncompressedSize, diskBytes, meta, profile); err != nil {
		return d.StorageError(err, store.DiskPath(name), stream.UncompressedSize, diskBytes)
	}
	return nil
}

// CreateArch is the guest architecture a new simulator gets: the flag
// when given, ARM64 for a local image without it (existing scripts pass ARM64
// images), and this host's default otherwise. Native Windows runs only the
// ARM64 guest.
func CreateArch(flag, image, goos string, arch vm.Arch) (vm.Arch, error) {
	switch {
	case flag != "":
		parsed, err := vm.ParseArch(flag)
		if err != nil {
			return "", err
		}
		arch = parsed
	case image != "":
		arch = vm.ArchARM64
	}
	if arch == vm.ArchAMD64 && goos == "windows" {
		return "", errors.New("--arch amd64 is not available on native Windows: the simulator there runs the ARM64 guest")
	}
	return arch, nil
}

// DiskBytes validates the requested capacity before any network or storage operation.
func DiskBytes(diskGiB int) (int64, error) {
	if diskGiB <= 0 || int64(diskGiB) > math.MaxInt64>>30 {
		return 0, fmt.Errorf("VM disk size must be between 1 and %d GiB", math.MaxInt64>>30)
	}
	return int64(diskGiB) << 30, nil
}

// Available returns free bytes on the volume used by a new VM.
// A new VM's directory does not exist yet. Query its closest existing parent,
// which also respects a configured store on a different volume from the home.
func (d DiskSpace) Available(path string) (int64, bool) {
	for {
		if _, err := os.Stat(path); err == nil {
			return d(path)
		} else if !os.IsNotExist(err) {
			return 0, false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, false
		}
		path = parent
	}
}

// Check verifies space for an image. Only reject a known image requirement. Compressed images may not declare
// their unpacked size; the virtual disk capacity is not an allocation estimate.
func (d DiskSpace) Check(path string, imageBytes int64) error {
	if imageBytes <= 0 {
		return nil
	}
	available, ok := d.Available(filepath.Dir(path))
	if !ok || available >= imageBytes {
		return nil
	}
	return fmt.Errorf("not enough free disk space for VM image at %s: needs at least %.1f GiB, but only %.1f GiB is free; free up space and try again",
		path, float64(imageBytes)/(1<<30), float64(available)/(1<<30))
}

// StorageError augments disk-full errors with volume-specific recovery guidance.
func (d DiskSpace) StorageError(err error, path string, imageBytes, diskBytes int64) error {
	if !vm.IsDiskFull(err) {
		return err
	}
	if spaceErr := d.Check(path, imageBytes); spaceErr != nil {
		return fmt.Errorf("%w: %w", spaceErr, err)
	}
	detail := fmt.Sprintf("free up space on the volume containing %s (%.1f GiB virtual disk capacity)", path, float64(diskBytes)/(1<<30))
	if available, ok := d.Available(filepath.Dir(path)); ok {
		detail += fmt.Sprintf("; %.1f GiB is currently free", float64(available)/(1<<30))
	}
	return fmt.Errorf("%w; %s and try again", err, detail)
}
