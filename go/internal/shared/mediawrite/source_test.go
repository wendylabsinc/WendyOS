package mediawrite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/osimage"
)

func TestResolverNeverDowngradesChecksumFailure(t *testing.T) {
	mismatch := &osimage.ChecksumError{Want: "one", Got: "two"}
	r := Resolver{
		Seekable: func(context.Context) (string, error) { return "", fmt.Errorf("image: %w", mismatch) },
		BlockMap: func(context.Context) (string, error) { t.Fatal("map requested"); return "", nil },
		Full: func(context.Context) (*diskimage.Stream, error) {
			t.Fatal("second download attempted")
			return nil, nil
		},
	}
	if _, err := r.Resolve(t.Context()); !errors.Is(err, mismatch) {
		t.Fatalf("lost checksum error: %v", err)
	}
}

func TestBlockMapCancellationKeepsPreviousFile(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		cancel()
		<-req.Context().Done()
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "image.bmap")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DownloadMap(ctx, server.URL, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "original" {
		t.Fatalf("cache replaced: %q %v", b, err)
	}
}
