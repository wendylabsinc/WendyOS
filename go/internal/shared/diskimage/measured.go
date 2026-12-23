package diskimage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// VerifySHA256 verifies a local artifact against its pinned manifest checksum.
func VerifySHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hashing %s: %w", filepath.Base(path), err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("download checksum mismatch: got %s, manifest says %s", got, want)
	}
	return nil
}

// OpenMeasured opens a local image and returns a stream at byte zero. The caller
// must close it. Unknown-size gzip/zstd streams are measured before writing. The
// capacity limit bounds decompression and rejects oversized images after at most
// one byte beyond the selected media's capacity. Reopen from byte zero to write.
func OpenMeasured(ctx context.Context, path string, capacity int64) (*Stream, error) {
	if capacity <= 0 || capacity == int64(^uint64(0)>>1) {
		return nil, fmt.Errorf("invalid target capacity")
	}
	s, err := openForMeasurement(path)
	if err != nil {
		return nil, err
	}
	if s.UncompressedSize > capacity {
		s.Close()
		return nil, fmt.Errorf("image exceeds the target capacity")
	}
	if s.UncompressedSize > 0 {
		return s, nil
	}
	size, err := io.Copy(io.Discard, io.LimitReader(contextReader{ctx: ctx, reader: s}, capacity+1))
	closeErr := s.Close()
	if err != nil {
		return nil, fmt.Errorf("measuring decompressed image: %w", err)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if size <= 0 || size > capacity {
		return nil, fmt.Errorf("decompressed image is empty or exceeds the target capacity")
	}
	s, err = openForMeasurement(path)
	if err != nil {
		return nil, err
	}
	s.UncompressedSize = size
	return s, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func openForMeasurement(path string) (*Stream, error) {
	s, err := Open(path)
	if err == nil || !IsZstd(path) {
		return s, err
	}
	// Published seekable-zstd images report size through their footer. Also
	// accept ordinary zstd frames, whose size may need a bounded measuring pass.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	d, err := zstd.NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Stream{ReadCloser: &zstdStream{Decoder: d, file: f}}, nil
}

type zstdStream struct {
	*zstd.Decoder
	file *os.File
}

func (s *zstdStream) Close() error { s.Decoder.Close(); return s.file.Close() }
