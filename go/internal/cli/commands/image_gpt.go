package commands

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/diskfs/go-diskfs/backend"
	"github.com/wendylabsinc/wendy/go/internal/shared/mediawrite"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/t234"
)

type imageGPT = mediawrite.GPT
type imageFit = mediawrite.Fit

func fitImageToDrive(imageSize int64, layout *imageGPT, d drive) (imageFit, error) {
	fit, err := mediawrite.FitImage(imageSize, layout, d.SizeBytes)
	return fit, describeDriveError(d, err)
}

func describeDriveError(d drive, err error) error {
	var small *mediawrite.CapacityError
	if errors.As(err, &small) {
		hint := driveTooSmallError(d, formatBytes(small.Required))
		var failure *mediawrite.WriteError
		if errors.As(err, &failure) {
			return &mediawrite.WriteError{Primary: failure.Primary, Fallback: hint, Retried: failure.Retried}
		}
		return hint
	}
	return err
}

// gptRelocationError is a failure to rewrite the GPT for the drive's size
// after the image itself was written. Writing the image again would not help,
// so the full-image fallback is not tried for it.
type gptRelocationError struct {
	drive string
	err   error
}

func (e *gptRelocationError) Error() string {
	return fmt.Sprintf("the image was written, but rewriting its partition table for the size of %s failed: %v", e.drive, e.err)
}

func (e *gptRelocationError) Unwrap() error { return e.err }

// relocateGPTOnDevice rewrites the GPT on a freshly written drive for the
// drive's size, which it reads from the device itself.
func relocateGPTOnDevice(dev *os.File) error {
	size, err := t234.BlockDeviceSize(dev)
	if err != nil {
		return err
	}
	return relocateGPT(dev, size)
}

func relocateGPT(dev backend.WritableFile, size int64) error {
	err := mediawrite.RelocateGPT(dev, size)
	var small *mediawrite.CapacityError
	if errors.As(err, &small) {
		return fmt.Errorf("its partitions need %s but the drive holds %s", formatBytes(small.Required), formatBytes(small.Capacity))
	}
	return err
}

// runGPTRelocate is the body of the hidden __gpt-relocate helper, which macOS
// and Linux re-exec under sudo after writing an image to a drive of another
// size than the image's GPT declares. It runs as root.
func runGPTRelocate(devicePath string) (retErr error) {
	if err := validateDeviceTarget(devicePath); err != nil {
		return err
	}
	dev, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("opening device %s: %w", devicePath, err)
	}
	defer func() {
		if cerr := dev.Close(); cerr != nil && retErr == nil {
			retErr = fmt.Errorf("closing device %s: %w", devicePath, cerr)
		}
	}()
	if err := relocateGPTOnDevice(dev); err != nil {
		return err
	}
	// macOS raw character devices reject fsync with ENOTTY; the parent runs
	// sync(8) after this exits, as for the block-map write.
	if err := dev.Sync(); err != nil && !errors.Is(err, syscall.ENOTTY) {
		return fmt.Errorf("syncing device %s: %w", devicePath, err)
	}
	return nil
}
