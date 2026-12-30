package mediawrite

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestBmapWriterVerifiesClippedBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writer   BmapWriter
		seekable bool
	}{
		{"stream", BmapWriter{}, false},
		{"seekable", BmapWriter{ChunkSize: 3, Writers: 4}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := []byte("0123456789abcdef")
			b := &Bmap{BlockSize: 8, ImageSize: int64(len(src)), Ranges: []BmapRange{{First: 0, Last: 1, Checksum: fmt.Sprintf("%x", sha256.Sum256(src))}}}
			dst := &memReadWriterAt{buf: bytes.Repeat([]byte{'_'}, len(src))}
			clipped := ClipWrites(dst, 7)
			apply := func() error {
				r := bytes.NewReader(src)
				if tc.seekable {
					return tc.writer.ApplySeekable(r, clipped, b, nil)
				}
				return tc.writer.Apply(r, clipped, b, nil)
			}
			if err := apply(); err != nil {
				t.Fatal(err)
			}
			if got := string(dst.buf); got != "0123456_________" {
				t.Fatalf("clipped data = %q", got)
			}
			src[15] ^= 1
			if err := apply(); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("corrupt tail: got %v", err)
			}
		})
	}
}
