package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/projectpush"

type cachedManifest = projectpush.Manifest

var manifestCacheTestDir string

func loadManifestCache(digest string) (*cachedManifest, bool) {
	return projectpush.Cache(manifestCacheTestDir).Load(digest)
}
