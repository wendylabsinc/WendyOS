package lteverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
)

// PKI publishes trusted_root_ecdsa.json under each deployment's platform
// Code-Signing CA. Select it from enrollment only, never from an image,
// bundle, caller URL or development override.
const (
	devRoot  = "https://crl.dev.pki.wendy.sh/178cb59d-21b9-478c-80da-c2cd7f13e6d6/trusted_root_ecdsa.json"
	prodRoot = "https://crl.pki.wendy.dev/23f109c0-da79-44f6-b2d8-904174572345/trusted_root_ecdsa.json"
	maxRoot  = 1 << 20
)

// Runtime reads the exact blobs imported into containerd. Import is online,
// but launch, restore and rechecking an existing container must work offline.
type Runtime struct {
	dir          string
	enrolledHost func() string
	blobs        content.Provider
	client       *http.Client
}

func NewRuntime(dir string, enrolledHost func() string, blobs content.Provider) *Runtime {
	return &Runtime{dir: dir, enrolledHost: enrolledHost, blobs: blobs, client: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (r *Runtime) rootLocation() (url, path string, err error) {
	switch r.enrolledHost() {
	case "api.dev.wendy.sh:443", "api.dev.wendy.dev:443":
		url = devRoot
	case "api.wendy.dev:443", "api.wendy.sh:443":
		url = prodRoot
	default:
		return "", "", errors.New("lteverify: no signing authority for this enrollment")
	}
	// A change of CA or deployment must never reuse the previous roots.
	return url, filepath.Join(r.dir, "lte-trust-"+hexSHA256([]byte(url))+".json"), nil
}

// PrepareLTEApp refreshes the trust bundle on release import. Only replace
// the offline copy once the newly imported image verifies against it.
func (r *Runtime) PrepareLTEApp(ctx context.Context, imageDigest string) error {
	url, path, err := r.rootLocation()
	if err != nil {
		return err
	}
	img, err := r.load(ctx, imageDigest)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("lteverify: fetching trust bundle: HTTP %d", resp.StatusCode)
	}
	roots, err := io.ReadAll(io.LimitReader(resp.Body, maxRoot+1))
	if err != nil {
		return err
	}
	if len(roots) > maxRoot {
		return errors.New("lteverify: oversized trust bundle")
	}
	if err := VerifyImage(roots, img, AppID, ""); err != nil {
		return err
	}
	return atomicfile.Write(path, roots, 0600)
}

func (r *Runtime) VerifyLTEApp(ctx context.Context, appID, serviceName, imageDigest string) error {
	if appID != AppID || serviceName != "" {
		return errors.New("lteverify: wrong app or service")
	}
	_, path, err := r.rootLocation()
	if err != nil {
		return err
	}
	roots, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("lteverify: reading cached trust bundle: %w", err)
	}
	img, err := r.load(ctx, imageDigest)
	if err != nil {
		return err
	}
	return VerifyImage(roots, img, appID, serviceName)
}

func (r *Runtime) load(ctx context.Context, imageDigest string) (Image, error) {
	raw, err := r.readBlob(ctx, digest.Digest(imageDigest), maxManifest)
	if err != nil {
		return Image{}, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Image{}, err
	}
	cfg, err := r.readBlob(ctx, m.Config.Digest, maxConfig)
	if err != nil {
		return Image{}, err
	}
	return Image{Digest: imageDigest, Manifest: raw, Config: cfg, Layers: m.Layers}, nil
}

// Pass only the digest to the content provider. Embedded descriptor data
// and URLs cannot stand in for the bytes containerd actually stored.
func (r *Runtime) readBlob(ctx context.Context, d digest.Digest, limit int64) ([]byte, error) {
	if d.Validate() != nil || d.Algorithm() != digest.SHA256 {
		return nil, errors.New("lteverify: expected SHA-256 blob")
	}
	f, err := r.blobs.ReaderAt(ctx, ocispec.Descriptor{Digest: d})
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if f.Size() < 1 || f.Size() > limit {
		return nil, fmt.Errorf("lteverify: blob size %d outside limit %d", f.Size(), limit)
	}
	b := make([]byte, f.Size())
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, f.Size()), b); err != nil {
		return nil, err
	}
	if digest.FromBytes(b) != d {
		return nil, errors.New("lteverify: blob digest mismatch")
	}
	return b, nil
}
