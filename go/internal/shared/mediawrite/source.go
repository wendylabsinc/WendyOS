package mediawrite

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/osimage"
)

// Resolver selects one image for a release. A host supplies its own cache,
// download credentials and UI. Seekable and Cached return verified paths.
// A failed Seekable checksum must wrap osimage.ChecksumError. BlockMap
// returns the cache path even when a refresh of an existing map failed.
type Resolver struct {
	Seekable func(context.Context) (string, error)
	Cached   func() string
	BlockMap func(context.Context) (string, error)
	Full     func(context.Context) (*diskimage.Stream, error)
	// Notice reports recoverable errors. cached means an existing map was usable.
	Notice func(reason error, cached bool)
}

func (r Resolver) note(err error, cached bool) {
	if r.Notice != nil {
		r.Notice(err, cached)
	}
}

// Resolve prefers a mapped seekable image, then a sequential copy of the
// same file. It opens the ordinary download only if neither is usable.
// The caller closes any stream on the returned source.
func (r Resolver) Resolve(ctx context.Context) (*Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var local string
	if r.Seekable != nil && r.BlockMap != nil {
		path, err := r.Seekable(ctx)
		var mismatch *osimage.ChecksumError
		switch {
		case errors.As(err, &mismatch), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, err
		case err != nil:
			r.note(fmt.Errorf("could not fetch seekable image (%w)", err), false)
		default:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			local = path
			candidate, b := r.resolveMap(ctx, path, 0)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if b != nil {
				return &Source{SeekablePath: path, MapPath: candidate, ImageSize: b.ImageSize, MappedBytes: MappedBytes(b)}, nil
			}
		}
	} else if r.Cached != nil {
		local = r.Cached()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if local != "" {
		stream, err := diskimage.OpenZstd(local)
		if err == nil {
			return &Source{Stream: stream}, nil
		}
		r.note(fmt.Errorf("could not open %s (%w)", local, err), false)
	}
	if r.Full == nil {
		return nil, errors.New("no full image available")
	}
	stream, err := r.Full(ctx)
	if err != nil {
		return nil, fmt.Errorf("opening OS image: %w", err)
	}
	if stream == nil {
		return nil, errors.New("missing OS image stream")
	}
	src := &Source{Stream: stream}
	if r.BlockMap != nil && ctx.Err() == nil {
		if path, b := r.resolveMap(ctx, "", stream.UncompressedSize); b != nil {
			src.MapPath = path
			src.ImageSize = b.ImageSize
		}
	}
	if err := ctx.Err(); err != nil {
		stream.Close()
		return nil, err
	}
	return src, nil
}

func (r Resolver) resolveMap(ctx context.Context, seekable string, size int64) (string, *Bmap) {
	path, fetchErr := r.BlockMap(ctx)
	if fetchErr != nil && (path == "" || seekable == "") {
		r.note(fetchErr, false)
		return "", nil
	}
	data, err := os.ReadFile(path)
	var b *Bmap
	if err == nil {
		b, err = ParseBmap(data)
	}
	if fetchErr != nil {
		// A cached map is only useful if it describes this exact image size.
		// Range checksums are still verified during the actual write.
		if err == nil {
			if file, openErr := diskimage.OpenSeekableZstd(seekable); openErr == nil {
				defer file.Close()
				if file.Size() == b.ImageSize {
					r.note(fetchErr, true)
					return path, b
				}
			}
		}
		r.note(fetchErr, false)
		return "", nil
	}
	if err != nil {
		r.note(fmt.Errorf("block map unusable (%w)", err), false)
		return "", nil
	}
	if size > 0 && b.ImageSize != size {
		r.note(fmt.Errorf("block map is for a %d-byte image but this image is %d bytes", b.ImageSize, size), false)
		return "", nil
	}
	return path, b
}
