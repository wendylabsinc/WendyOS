// Package diskimage opens disk images and keeps measured sizes and progress in sync.
package diskimage

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// CacheDir returns the OS image cache directory, creating it when needed.
func CacheDir() (string, error) {
	base, err := config.CacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "os-images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating OS cache directory: %w", err)
	}
	return dir, nil
}

type zipReadCloser struct {
	archive *zip.ReadCloser
	entry   io.ReadCloser
}

func (z *zipReadCloser) Read(p []byte) (int, error) { return z.entry.Read(p) }

func (z *zipReadCloser) Close() error {
	err := z.entry.Close()
	if err2 := z.archive.Close(); err == nil {
		err = err2
	}
	return err
}

// OpenZip opens a zip archive and returns a streaming reader over
// the first .img, .raw, .wic, or .sdimg entry it finds. The zip directory
// stores an exact 64-bit uncompressed size, so the stream carries it for
// byte-accurate progress. The caller must Close the returned reader.
func OpenZip(zipPath string) (*Stream, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("opening zip: %w", err)
	}

	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f.Name))
		// .sdimg is the disk image older Raspberry Pi releases shipped.
		if ext != ".img" && ext != ".raw" && ext != ".wic" && ext != ".sdimg" {
			continue
		}

		rc, err := f.Open()
		if err != nil {
			r.Close()
			return nil, fmt.Errorf("opening %s in zip: %w", f.Name, err)
		}

		size := int64(f.UncompressedSize64)
		if size == 0 {
			size = f.FileInfo().Size()
		}
		if size == 0 {
			rc.Close()
			r.Close()
			return nil, fmt.Errorf("zip entry %s has unknown uncompressed size", f.Name)
		}

		return &Stream{
			ReadCloser:       &zipReadCloser{archive: r, entry: rc},
			UncompressedSize: size,
		}, nil
	}

	r.Close()
	return nil, fmt.Errorf("no .img, .raw, .wic, or .sdimg file found in zip archive")
}

// Stream couples a streaming image reader with the size information
// available for driving a progress bar. Exactly one of two progress modes
// applies: when UncompressedSize is non-zero it is exact and the bar tracks
// decompressed bytes written; otherwise CompressedRead/CompressedSize track
// how much of the compressed source has been consumed.
type Stream struct {
	io.ReadCloser
	// UncompressedSize is the exact decompressed byte count, or 0 when the
	// source cannot report one reliably.
	UncompressedSize int64
	// CompressedRead reports compressed source bytes consumed so far.
	// nil when UncompressedSize is known.
	CompressedRead func() int64
	// CompressedSize is the total compressed source size in bytes.
	CompressedSize int64
	// SourcePath is the compressed file on disk; set when UncompressedSize
	// can be determined by MeasureUncompressedSize.
	SourcePath string
}

// MeasureUncompressedSize determines the exact decompressed size by
// decompressing the source once and counting the bytes, then records it in a
// sidecar file so later flashes of the same image skip the pass. No-op when
// the size is already known or the source is not measurable. progress
// receives (compressedBytesRead, compressedTotal).
func (s *Stream) MeasureUncompressedSize(progress func(read, total int64)) error {
	return s.MeasureUncompressedSizeContext(context.Background(), progress)
}

func (s *Stream) MeasureUncompressedSizeContext(ctx context.Context, progress func(read, total int64)) error {
	if s.UncompressedSize > 0 || s.SourcePath == "" {
		return nil
	}
	size, err := measureGzipImage(ctx, s.SourcePath, progress)
	if err != nil {
		return err
	}
	s.UncompressedSize = size
	WriteImageSizeSidecar(s.SourcePath, s.CompressedSize, size)
	return nil
}

// MeasureGzipImage decompresses the gzip file at path, discarding the bytes,
// and returns the exact decompressed size. This is the only reliable way to
// size a gzip stream: the ISIZE trailer is truncated mod 2^32, and the
// compressed-consumption fraction is wildly nonlinear for zero-heavy disk
// images. The pass is CPU-bound and costs a few tens of seconds for a
// multi-GiB image, against minutes of disk writing.
func MeasureGzipImage(path string, progress func(read, total int64)) (int64, error) {
	return measureGzipImage(context.Background(), path, progress)
}

func measureGzipImage(ctx context.Context, path string, progress func(read, total int64)) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening gzip image: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat gzip image: %w", err)
	}

	cr := &countingReader{r: f}
	gr, err := gzip.NewReader(cr)
	if err != nil {
		return 0, fmt.Errorf("creating gzip reader: %w", err)
	}
	defer gr.Close()

	var size int64
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, readErr := gr.Read(buf)
		size += int64(n)
		if progress != nil && n > 0 {
			progress(cr.n.Load(), info.Size())
		}
		if readErr == io.EOF {
			return size, nil
		}
		if readErr != nil {
			return 0, fmt.Errorf("decompressing image: %w", readErr)
		}
	}
}

// imageSizeSidecar caches a measured decompressed size next to the compressed
// image, keyed to the compressed size so a replaced file invalidates it.
type imageSizeSidecar struct {
	CompressedSize   int64 `json:"compressed_size"`
	UncompressedSize int64 `json:"uncompressed_size"`
}

func imageSizeSidecarPath(imagePath string) string { return imagePath + ".size" }

// readImageSizeSidecar returns the cached decompressed size for imagePath,
// or 0 when no valid sidecar exists for the given compressed size.
func readImageSizeSidecar(imagePath string, compressedSize int64) int64 {
	data, err := os.ReadFile(imageSizeSidecarPath(imagePath))
	if err != nil {
		return 0
	}
	var sc imageSizeSidecar
	if json.Unmarshal(data, &sc) != nil || sc.CompressedSize != compressedSize || sc.UncompressedSize <= 0 {
		return 0
	}
	return sc.UncompressedSize
}

// WriteImageSizeSidecar persists a measured size. Best-effort: a failure just
// means the next flash measures again.
func WriteImageSizeSidecar(imagePath string, compressedSize, uncompressedSize int64) {
	data, err := json.Marshal(imageSizeSidecar{
		CompressedSize:   compressedSize,
		UncompressedSize: uncompressedSize,
	})
	if err != nil {
		return
	}
	_ = os.WriteFile(imageSizeSidecarPath(imagePath), data, 0o644)
}

// countingReader counts bytes read through it. The count is read from a
// progress goroutine while Read is called from the dd-feeding goroutine,
// hence the atomic.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// gzipReadCloser wraps a gzip.Reader so that closing it also closes the
// underlying file, matching the io.ReadCloser contract.
type gzipReadCloser struct {
	gz *gzip.Reader
	f  *os.File
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipReadCloser) Close() error {
	err := g.gz.Close()
	if err2 := g.f.Close(); err == nil {
		err = err2
	}
	return err
}

// OpenGzip opens a gzip-compressed image file and returns a streaming
// reader over the decompressed bytes. The gzip format cannot report the
// uncompressed size of large images — its ISIZE trailer is stored mod 2^32,
// so a 19.2 GiB image reports 3.2 GiB and the progress bar overshoots its
// total. The exact size comes from a sidecar written by a previous
// MeasureUncompressedSize pass when available; otherwise it is 0 and the
// caller should measure (or fall back to compressed-consumption progress).
func OpenGzip(path string) (*Stream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening gzip image: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat gzip image: %w", err)
	}

	cr := &countingReader{r: f}
	gr, err := gzip.NewReader(cr)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("creating gzip reader: %w", err)
	}
	return &Stream{
		ReadCloser:       &gzipReadCloser{gz: gr, f: f},
		UncompressedSize: readImageSizeSidecar(path, info.Size()),
		CompressedRead:   cr.n.Load,
		CompressedSize:   info.Size(),
		SourcePath:       path,
	}, nil
}

// IsGzip returns true when path begins with the gzip magic bytes (0x1f 0x8b).
// Used to detect compressed images regardless of file extension — GCS images
// are sometimes served as .img.gz but cached under the .img extension.
func IsGzip(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [2]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && magic[0] == 0x1f && magic[1] == 0x8b
}

// VM downloads and content-addressed cache entries have extensionless format
// names (.img/.image). Identify ZIP containers by their signature as well.
func isZipFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == "PK\x03\x04" || string(magic[:]) == "PK\x05\x06" || string(magic[:]) == "PK\x07\x08"
}

// Open opens an arbitrary local file for streaming.
// ZIP, gzip and zstd are detected by content, independently of cache filenames.
// ZIP archives yield their first image entry; other files are raw disk images.
func Open(imagePath string) (*Stream, error) {
	if strings.HasSuffix(strings.ToLower(imagePath), ".zip") || isZipFile(imagePath) {
		return OpenZip(imagePath)
	}
	if IsGzip(imagePath) {
		return OpenGzip(imagePath)
	}
	if IsZstd(imagePath) {
		return OpenZstd(imagePath)
	}
	return openRawImageStream(imagePath)
}

// openRawImageStream opens an uncompressed image file; its size on disk is
// the exact byte count that will be written.
func openRawImageStream(path string) (*Stream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening image: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat image: %w", err)
	}
	return &Stream{ReadCloser: f, UncompressedSize: info.Size()}, nil
}
