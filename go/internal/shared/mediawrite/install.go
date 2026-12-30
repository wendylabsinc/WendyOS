package mediawrite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
)

// Source describes either a borrowed sequential stream (optionally mapped)
// or a seekable image with its block map. The caller closes the original stream.
type Source struct {
	Stream                 *diskimage.Stream
	SeekablePath, MapPath  string
	ImageSize, MappedBytes int64
}

// Attempt describes one bounded write. RetryCause is set only for a full
// copy after a mapped write failed. Reader is valid only during Write.
type Attempt struct {
	Reader                io.Reader
	SeekablePath, MapPath string
	Size, Total           int64
	Fit                   Fit
	RetryCause            error
}

// Installer runs after the host has acquired permission to erase one target.
// Prepare must unmount that target. Write must finish all I/O before returning.
// Reopen must revalidate the cached artifact before returning a fresh stream.
// The installer owns and closes this second stream.
type Installer struct {
	Capacity int64
	Check    func(*GPT) error
	Prepare  func() error
	Write    func(Attempt) error
	Reopen   func(context.Context) (*diskimage.Stream, error)
}

// StopError marks a failure after which even a different write method is
// unsafe, such as failed partition relocation or losing the progress UI.
type StopError struct{ Err error }

func (e *StopError) Error() string { return e.Err.Error() }
func (e *StopError) Unwrap() error { return e.Err }

// WriteError preserves both failures and whether a second write actually began.
type WriteError struct {
	Primary, Fallback error
	Retried           bool
}

func (e *WriteError) Error() string {
	if e.Retried {
		return fmt.Sprintf("%v; full-image fallback also failed: %v", e.Primary, e.Fallback)
	}
	return fmt.Sprintf("%v; full-image fallback skipped: %v", e.Primary, e.Fallback)
}
func (e *WriteError) Unwrap() []error { return []error{e.Primary, e.Fallback} }

// Install checks layout and capacity before releasing the target from the
// filesystem. It allows at most one sequential retry, never after cancellation,
// a device failure or a failed GPT rewrite. It returns the final write total.
func (i Installer) Install(ctx context.Context, src Source) (int64, error) {
	if i.Prepare == nil || i.Write == nil {
		return 0, errors.New("missing media writer or preparation callback")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	a := Attempt{SeekablePath: src.SeekablePath, MapPath: src.MapPath, Size: src.ImageSize}
	var layout *GPT
	switch {
	case src.SeekablePath != "":
		if src.Stream != nil || src.MapPath == "" {
			return 0, errors.New("seekable write requires one image and a block map")
		}
		layout = ReadGPTFrom(func() (io.ReadCloser, error) { return diskimage.OpenSeekableZstd(src.SeekablePath) })
	case src.Stream != nil && src.Stream.ReadCloser != nil:
		if src.Stream.UncompressedSize > 0 {
			a.Size = src.Stream.UncompressedSize
		}
		layout = PeekGPT(src.Stream)
		a.Reader = src.Stream
	default:
		return 0, errors.New("missing image stream")
	}
	if i.Check != nil {
		if err := i.Check(layout); err != nil {
			return 0, err
		}
	}
	fit, err := FitImage(a.Size, layout, i.Capacity)
	if err != nil {
		return 0, err
	}
	a.Fit = fit
	switch {
	case src.SeekablePath != "":
		a.Total = src.MappedBytes
	case src.MapPath != "":
		a.Total = a.Size
	default:
		a.Total = fit.SequentialTotal(a.Size)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := i.Prepare(); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	primary := i.Write(a)
	if primary == nil {
		return a.Total, nil
	}
	var stop *StopError
	if a.MapPath == "" || i.Reopen == nil || errors.As(primary, &stop) ||
		errors.Is(primary, context.Canceled) || errors.Is(primary, context.DeadlineExceeded) || DeviceFailure(primary) {
		return 0, primary
	}
	skipped := func(err error) (int64, error) { return 0, &WriteError{Primary: primary, Fallback: err} }
	if err := ctx.Err(); err != nil {
		return skipped(err)
	}
	s, err := i.Reopen(ctx)
	if err != nil {
		return skipped(err)
	}
	if s == nil || s.ReadCloser == nil {
		return skipped(errors.New("missing fallback stream"))
	}
	defer s.Close()
	if err := ctx.Err(); err != nil {
		return skipped(err)
	}
	// Recheck the reopened image itself. Its layout can differ from the
	// original map, which is exactly why the sparse write may have failed.
	layout = PeekGPT(s)
	if i.Check != nil {
		if err := i.Check(layout); err != nil {
			return skipped(err)
		}
	}
	fit, err = FitImage(s.UncompressedSize, layout, i.Capacity)
	if err != nil {
		return skipped(err)
	}
	if err := ctx.Err(); err != nil {
		return skipped(err)
	}
	total := fit.SequentialTotal(s.UncompressedSize)
	if err := i.Write(Attempt{Reader: s, Size: s.UncompressedSize, Total: total, Fit: fit, RetryCause: primary}); err != nil {
		return 0, &WriteError{Primary: primary, Fallback: err, Retried: true}
	}
	return total, nil
}

// deviceMarkers are substrings that indicate a flash failure came from the
// target device or its file descriptor — the canonical errno strings the OS
// prints plus our own short-write guard. Text matching (not just errors.Is) is
// required because the elevated __bmap-write child's device errors reach the
// parent only as stderr text, and dd reports them as plain strings
// ("Permission denied").
var deviceMarkers = []string{
	"permission denied",         // EACCES
	"operation not permitted",   // EPERM
	"read-only file system",     // EROFS
	"no space left",             // ENOSPC
	"no such device or address", // ENXIO (Linux)
	"device not configured",     // ENXIO (macOS)
	"no such device",            // ENODEV
	"input/output error",        // EIO
	"short write",               // our own truncated-write guard
}

// DeviceFailure reports whether a fast-path (bmap/seekable) write failed
// because the target device rejected or lost the write — permissions, a
// read-only card lock, no space, the device vanished, an I/O error, a short
// write. The dd fallback writes to the same device and cannot succeed, so these
// failures skip it and fail fast with the real error (WDY-1841). Every other
// cause — a bmap checksum/size mismatch, or an unrecognized failure — still
// falls back, preserving the historical behavior.
func DeviceFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, m := range deviceMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}
