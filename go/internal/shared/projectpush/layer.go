package projectpush

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunk"
)

// Layer addresses a single image layer's COMPRESSED blob plus the metadata
// needed to decompress it. The compressed bytes are NOT held in memory for the
// real deploy path: TarPath/Offset/Size point at the layer's bytes inside the
// on-disk OCI tar, streamed on demand (see CompressedReader). Decompression is
// deferred so callers that resolve a layer from the manifest cache never pay to
// read or decompress it. Blob is an in-memory fallback used by tests.
type Layer struct {
	Digest    string // compressed OCI layer blob digest ("sha256:<hex>") — stable cache key
	DiffID    string // uncompressed layer digest from the image config's rootfs.diff_ids; "" when unavailable
	MediaType string // OCI/Docker layer media type (drives decompression)

	Blob []byte // compressed bytes, when held in memory (tests / small blobs)

	TarPath string // path to the OCI tar holding the compressed blob, when file-backed
	Offset  int64  // byte offset of the compressed blob within TarPath
	Size    int64  // compressed blob length
}

// CompressedReader opens the layer's compressed bytes as a stream. The caller
// must Close it. File-backed layers reopen the OCI tar (one fd per call, so
// concurrent layers don't share state); in-memory layers wrap Blob.
func (l Layer) CompressedReader() (io.ReadCloser, error) {
	if l.TarPath != "" {
		f, err := os.Open(l.TarPath)
		if err != nil {
			return nil, fmt.Errorf("open OCI tar: %w", err)
		}
		return &sectionReadCloser{Reader: io.NewSectionReader(f, l.Offset, l.Size), c: f}, nil
	}
	return io.NopCloser(bytes.NewReader(l.Blob)), nil
}

// sectionReadCloser couples a SectionReader with the file it reads from so the
// fd is released on Close.
type sectionReadCloser struct {
	io.Reader
	c io.Closer
}

func (s *sectionReadCloser) Close() error { return s.c.Close() }

// Decompress returns the raw (uncompressed) tar bytes for the layer in memory.
// Prefer decompressLayerToTemp for large layers so the tar never sits in RAM.
func (l Layer) Decompress() ([]byte, error) {
	cr, err := l.CompressedReader()
	if err != nil {
		return nil, err
	}
	defer cr.Close()
	r, cleanup, err := LayerTarReader(cr, l.MediaType)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("decompress layer: %w", err)
	}
	return out, nil
}

// TotalCompressedBytes sums the compressed blob sizes of the image's
// layers (Size for file-backed layers, len(Blob) for in-memory ones).
func TotalCompressedBytes(layers []Layer) int64 {
	var total int64
	for _, l := range layers {
		if l.TarPath != "" {
			total += l.Size
		} else {
			total += int64(len(l.Blob))
		}
	}
	return total
}

// LayerTarReader wraps a compressed layer stream with the decompressor selected
// by media type, returning the raw (uncompressed) tar reader plus a cleanup func
// that releases the decompressor. The reader should be fully consumed first.
func LayerTarReader(compressed io.Reader, mediaType string) (io.Reader, func(), error) {
	switch {
	case mediaType == "application/vnd.oci.image.layer.v1.tar" ||
		mediaType == "application/vnd.docker.image.rootfs.diff.tar":
		// Uncompressed — the stream is already the raw tar.
		return compressed, func() {}, nil

	case strings.HasSuffix(mediaType, ".tar+gzip") ||
		strings.HasSuffix(mediaType, ".tar.gzip") ||
		mediaType == "application/vnd.docker.image.rootfs.diff.tar.gzip":
		gr, err := gzip.NewReader(compressed)
		if err != nil {
			return nil, nil, fmt.Errorf("gzip reader: %w", err)
		}
		return gr, func() { _ = gr.Close() }, nil

	case strings.HasSuffix(mediaType, ".tar+zstd") ||
		strings.HasSuffix(mediaType, ".tar.zstd"):
		dec, err := zstd.NewReader(compressed)
		if err != nil {
			return nil, nil, fmt.Errorf("zstd reader: %w", err)
		}
		return dec, func() { dec.Close() }, nil

	default:
		return nil, nil, fmt.Errorf("unsupported layer media type: %q", mediaType)
	}
}

// decompressedLayer is a layer's uncompressed tar spilled to a temp file so the
// whole layer never resides in RAM. Chunk it via ChunkReaderAt(f, size) and
// read missing chunk bytes with f.ReadAt; call Close to delete the temp file.
type decompressedLayer struct {
	f      *os.File
	size   int64
	diffID string // "sha256:<hex>" of the uncompressed tar
}

// Close closes and removes the backing temp file. It is safe to call once.
func (d *decompressedLayer) Close() {
	name := d.f.Name()
	_ = d.f.Close()
	_ = os.Remove(name)
}

// decompressLayerToTemp streams the layer's uncompressed tar into a temp file,
// computing its DiffID as it writes. Peak memory is the decompressor window
// (a few MiB) rather than the whole layer. The returned file is positioned for
// random access via ReadAt; the caller must Close it.
func decompressLayerToTemp(l Layer) (*decompressedLayer, error) {
	return decompressLayerToTempProgress(l, nil)
}

type progressWriteFunc func(int64)

func (fn progressWriteFunc) Write(p []byte) (int, error) {
	if fn != nil {
		fn(int64(len(p)))
	}
	return len(p), nil
}

// decompressLayerToTempProgress is decompressLayerToTemp with byte telemetry
// for the uncompressed stream. The callback runs on the copying goroutine.
func decompressLayerToTempProgress(l Layer, progress func(int64)) (*decompressedLayer, error) {
	cr, err := l.CompressedReader()
	if err != nil {
		return nil, err
	}
	defer cr.Close()
	r, cleanup, err := LayerTarReader(cr, l.MediaType)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	f, err := os.CreateTemp("", "wendy-layer-*")
	if err != nil {
		return nil, fmt.Errorf("create layer temp file: %w", err)
	}
	h := sha256.New()
	writers := []io.Writer{f, h}
	if progress != nil {
		writers = append(writers, progressWriteFunc(progress))
	}
	n, err := io.Copy(io.MultiWriter(writers...), r)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("decompress layer to disk: %w", err)
	}
	return &decompressedLayer{
		f:      f,
		size:   n,
		diffID: "sha256:" + hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// decompressAndChunkLayerToTemp fuses decompression, DiffID hashing, temp-file
// materialization, and content indexing into one pass over the raw tar. The
// previous cache-miss path wrote the whole layer and then reread it through
// ChunkReaderAt, which made a multi-GiB CUDA layer pay two full disk passes
// before upload could begin.
func decompressAndChunkLayerToTemp(l Layer, progress func(completed int64)) (*decompressedLayer, []chunk.Ref, error) {
	cr, err := l.CompressedReader()
	if err != nil {
		return nil, nil, err
	}
	defer cr.Close()
	r, cleanup, err := LayerTarReader(cr, l.MediaType)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	f, err := os.CreateTemp("", "wendy-layer-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create layer temp file: %w", err)
	}
	h := sha256.New()
	refs, n, err := chunk.ChunkStream(io.TeeReader(r, io.MultiWriter(f, h)), progress)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, nil, fmt.Errorf("decompress and index layer: %w", err)
	}
	return &decompressedLayer{
		f:      f,
		size:   n,
		diffID: "sha256:" + hex.EncodeToString(h.Sum(nil)),
	}, refs, nil
}
