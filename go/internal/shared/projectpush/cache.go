package projectpush

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/chunk"
)

// Manifest is the persisted chunk manifest for one OCI layer, keyed by
// the layer's compressed blob digest. Because the compressed digest is stable
// across builds for an unchanged layer (buildx reuses cached layers), a hit
// lets the uploader skip decompressing and re-chunking that layer entirely.
type Manifest struct {
	Version int      `json:"version"` // chunk.AlgoVersion the hashes were computed with
	DiffID  string   `json:"diff_id"` // "sha256:<hex>" of the uncompressed tar
	Size    int64    `json:"size"`    // length of the uncompressed tar
	Hashes  [][]byte `json:"hashes"`  // ordered raw 32-byte chunk sha256 digests
}

// Cache is a directory of per-layer manifests. The zero value uses the user cache.
type Cache string

// manifestCacheDir returns the on-disk directory for cached layer manifests,
// creating it if needed. Returns ("", false) when no cache location is
// available (caching is then silently skipped).
func (cache Cache) manifestCacheDir() (string, bool) {
	if string(cache) != "" {
		return string(cache), true
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(base, "wendy", "chunkmanifest")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false
	}
	return dir, true
}

// manifestCachePath maps a compressed layer digest ("sha256:<hex>") to its
// cache file path. The digest is sanitised to a flat filename.
func manifestCachePath(dir, layerDigest string) string {
	name := strings.NewReplacer(":", "_", "/", "_").Replace(layerDigest) + ".json"
	return filepath.Join(dir, name)
}

// Load returns the cached manifest for a compressed layer digest,
// or (nil, false) on any miss/error (treated as a cache miss).
func (cache Cache) Load(layerDigest string) (*Manifest, bool) {
	dir, ok := cache.manifestCacheDir()
	if !ok || layerDigest == "" {
		return nil, false
	}
	data, err := os.ReadFile(manifestCachePath(dir, layerDigest))
	if err != nil {
		return nil, false
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil || m.DiffID == "" {
		return nil, false
	}
	// Reject manifests produced by a different chunking algorithm: their hashes
	// no longer describe the chunks this build would emit, and pairing stale
	// hashes with a freshly chunked layer would corrupt reassembly.
	if m.Version != chunk.AlgoVersion {
		return nil, false
	}
	return &m, true
}

// Save persists a manifest for a compressed layer digest. Failures
// are non-fatal (the manifest is simply recomputed next time).
func (cache Cache) Save(layerDigest string, m *Manifest) {
	dir, ok := cache.manifestCacheDir()
	if !ok || layerDigest == "" {
		return
	}
	m.Version = chunk.AlgoVersion
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	path := manifestCachePath(dir, layerDigest)
	// Parallel builds may index the same layer. Publish one complete file at a time.
	tmp, err := os.CreateTemp(dir, ".chunkmanifest-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := tmp.Close(); err != nil || writeErr != nil {
		return
	}
	_ = os.Rename(tmp.Name(), path)
}
