package diskimage

import (
	"fmt"
	"io"
	"os"

	seekable "github.com/SaveTheRbtz/zstd-seekable-format-go/pkg"
	"github.com/klauspost/compress/zstd"
)

// SeekableImage is a random-access view over the decompressed bytes of a
// seekable-zstd image. It is NOT safe for concurrent use: callers drive it from
// a single goroutine (the flash loop). Close releases the decoder and file.
type SeekableImage struct {
	r    *seekable.Reader
	dec  *zstd.Decoder
	f    *os.File // nil when constructed from an in-memory ReadSeeker (tests)
	size int64
}

// OpenSeekableZstd opens a seekable-zstd file on disk.
func OpenSeekableZstd(path string) (*SeekableImage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening seekable image: %w", err)
	}
	return SeekableZstdFromFile(f)
}

// SeekableZstdFromFile builds a SeekableImage over an open file. It owns f
// from then on: f is closed on error, or by the image's Close.
func SeekableZstdFromFile(f *os.File) (*SeekableImage, error) {
	si, err := newSeekableImage(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	si.f = f
	return si, nil
}

// OpenSeekableZstdFromReader builds a SeekableImage over an in-memory source.
func OpenSeekableZstdFromReader(rs io.ReadSeeker) (*SeekableImage, error) {
	return newSeekableImage(rs)
}

func newSeekableImage(rs io.ReadSeeker) (*SeekableImage, error) {
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("zstd decoder: %w", err)
	}
	r, err := seekable.NewReader(rs, dec)
	if err != nil {
		dec.Close()
		return nil, fmt.Errorf("seekable reader: %w", err)
	}
	table, err := r.SeekTable()
	if err != nil {
		r.Close()
		dec.Close()
		return nil, fmt.Errorf("seek table: %w", err)
	}
	return &SeekableImage{r: r, dec: dec, size: int64(table.Size())}, nil
}

// zstdMagic is the 4-byte little-endian magic that begins every zstd frame,
// and therefore every seekable-zstd image (its first frame is an ordinary zstd
// frame). RFC 8878 §3.1.1.
var zstdMagic = [4]byte{0x28, 0xB5, 0x2F, 0xFD}

// IsZstd reports whether path begins with the zstd magic. Detection is by
// content, not extension — the publisher's OS image is a seekable .zst that may
// be cached under an .img name, mirroring IsGzip.
func IsZstd(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return magic == zstdMagic
}

// OpenZstd opens a seekable-zstd image as a sequential stream for the
// full-image (non-bmap) flash path — --no-bmap, `wendy os download` then
// install, or when no bmap is published. The seek table reports the exact
// decompressed size up front, so no measuring pass is needed.
func OpenZstd(path string) (*Stream, error) {
	si, err := OpenSeekableZstd(path)
	if err != nil {
		return nil, err
	}
	return &Stream{
		ReadCloser:       si,
		UncompressedSize: si.Size(),
	}, nil
}

func (s *SeekableImage) Size() int64 { return s.size }

func (s *SeekableImage) ReadAt(p []byte, off int64) (int, error) { return s.r.ReadAt(p, off) }

func (s *SeekableImage) Seek(off int64, whence int) (int64, error) { return s.r.Seek(off, whence) }

func (s *SeekableImage) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *SeekableImage) Close() error {
	err := s.r.Close()
	s.dec.Close()
	if s.f != nil {
		if e := s.f.Close(); err == nil {
			err = e
		}
	}
	return err
}
