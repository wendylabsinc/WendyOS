package managedvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/download"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/osimage"
)

// StorageKey is the manifest entry containing a bootable VM disk.
const StorageKey = "disk"

// FetchImage resolves the stable image for the selected architecture.
func FetchImage(ctx context.Context, arch vm.Arch, version string) (string, string, func(), error) {
	manifest, err := osimage.FetchCatalog(ctx)
	if err != nil {
		return "", "", nil, err
	}
	board := arch.BoardID()
	device, exists := manifest.Devices[board]
	if !exists {
		return "", "", nil, fmt.Errorf("no published %s image; provide a local image", board)
	}
	if version == "" {
		version = device.Latest
	}
	if version == "" {
		return "", "", nil, fmt.Errorf("no stable simulator release published; provide a version or local image")
	}
	dm, err := osimage.FetchManifest(ctx, device.ManifestPath)
	if err != nil {
		return "", "", nil, err
	}
	info, err := osimage.ResolveImage(dm, version, StorageKey)
	if err != nil {
		return "", "", nil, err
	}
	dir, err := diskimage.CacheDir()
	if err != nil {
		return "", "", nil, err
	}
	path, cleanup, err := CacheImage(dir, info,
		func(info *osimage.Image) (string, error) {
			return DownloadImage(ctx, dir, info.DownloadURL, download.Default())
		},
		func(path, digest string) error { return VerifyImage(ctx, path, digest) })
	return path, version, cleanup, err
}

// DownloadImage fetches a cancellable image without writing progress to the terminal.
// The caller owns the file on success. Failures remove it before returning.
func DownloadImage(ctx context.Context, dir, url string, policy download.Policy) (path string, retErr error) {
	f, err := os.CreateTemp(dir, "simulator-*.image")
	if err != nil {
		return "", err
	}
	path = f.Name()
	defer func() {
		if err := f.Close(); retErr == nil {
			retErr = err
		}
		if retErr != nil {
			_ = os.Remove(path)
			path = ""
		}
	}()
	err = policy.Download(ctx, url, f, 0, nil)
	var status download.StatusError
	switch {
	case err == nil:
		return path, nil
	case errors.As(err, &status):
		return path, fmt.Errorf("simulator image download returned HTTP %d", int(status))
	}
	return path, fmt.Errorf("downloading simulator image: %w", err)
}

// CacheImage verifies both new downloads and cache hits against the manifest digest.
func CacheImage(dir string, info *osimage.Image, download func(*osimage.Image) (string, error), verify func(string, string) error) (string, func(), error) {
	artifact := *info
	if info.ZstURL != "" {
		artifact.DownloadURL, artifact.Checksum, artifact.ImageSize = info.ZstURL, info.ZstChecksum, 0
	}
	digest := strings.ToLower(strings.TrimSpace(artifact.Checksum))
	if digest != "" {
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size {
			return "", nil, fmt.Errorf("invalid VM image SHA-256 in manifest")
		}
	}
	cached := filepath.Join(dir, "vm-sha256-"+digest+".image")
	if digest != "" {
		if err := verify(cached, digest); err == nil {
			return cached, func() {}, nil
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, err
		}
	}
	tmp, err := download(&artifact)
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(tmp) }
	if digest == "" {
		return tmp, cleanup, nil
	}
	if err := verify(tmp, digest); err != nil {
		cleanup()
		return "", nil, err
	}
	// Never remove an old cache file before the new download is verified.
	// A concurrent writer has the same digest and therefore identical bytes.
	if err := os.Rename(tmp, cached); err != nil {
		if verify(cached, digest) == nil {
			cleanup()
			return cached, func() {}, nil
		}
		// Windows cannot replace some open cache files. The verified temporary
		// artifact is still usable without deleting a file another reader uses.
		return tmp, cleanup, nil
	}
	return cached, func() {}, nil
}

// VerifyImage compares the downloaded image with a normalized SHA-256 digest.
func VerifyImage(ctx context.Context, path, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, contextReader{ctx: ctx, reader: f}); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("VM image checksum mismatch: got %s, manifest says %s; the build may have changed during download, retry", got, digest)
	}
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if err == io.EOF && r.ctx.Err() != nil {
		err = r.ctx.Err()
	}
	return n, err
}
