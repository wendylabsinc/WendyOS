package diskimage

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestInstallJobCompressedImageMeasurement(t *testing.T) {
	payload := bytes.Repeat([]byte("wendyos image bytes"), 4096)
	var gz bytes.Buffer
	writer := gzip.NewWriter(&gz)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	z, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressedZstd := z.EncodeAll(payload, nil)
	z.Close()
	for name, compressed := range map[string][]byte{"gzip": gz.Bytes(), "ordinary-zstd": compressedZstd} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "download.img")
			if err := os.WriteFile(path, compressed, 0600); err != nil {
				t.Fatal(err)
			}
			s, err := OpenMeasured(context.Background(), path, int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			if s.UncompressedSize != int64(len(payload)) {
				t.Fatalf("size=%d", s.UncompressedSize)
			}
			data, err := io.ReadAll(s)
			s.Close()
			if err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("stream was not reopened at byte zero: %v", err)
			}
			if s, err := OpenMeasured(context.Background(), path, int64(len(payload)-1)); err == nil {
				s.Close()
				t.Fatal("accepted decompressed image exceeding capacity")
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if s, err := OpenMeasured(ctx, path, int64(len(payload))); err == nil {
				s.Close()
				t.Fatal("measurement ignored cancellation")
			}
		})
	}
}
