package commands

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildcache"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
)

const defaultBuildCacheMaxBytes int64 = 100 << 30 // 100 GiB

// buildCacheMaxBytes is the size ceiling for the on-disk build caches. Override
// with WENDY_BUILD_CACHE_MAX_BYTES (bytes); a non-positive value disables the cap.
func buildCacheMaxBytes() int64 {
	if v := strings.TrimSpace(os.Getenv("WENDY_BUILD_CACHE_MAX_BYTES")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return defaultBuildCacheMaxBytes
}

// maintainBuildCaches runs the on-disk maintenance and also bounds the separate
// builder-side (buildkitd) cache. keep protects the active build's on-disk dirs.
func maintainBuildCaches(ctx context.Context, userCacheDir string, maxBytes int64, keep map[string]bool) (deduped, pruned int64) {
	deduped, pruned = buildcache.Maintain(userCacheDir, maxBytes, keep)
	pruneBuildkitDaemonCache(ctx, maxBytes)
	return deduped, pruned
}

// pruneBuildkitDaemonCache caps the OCI builder's daemon-side cache — a store
// distinct from the on-disk local cache export, which our file-level dedup/prune
// never touches (it lives inside the buildkitd container). `buildx prune
// --max-used-space` GCs it down to maxBytes and, unlike a create-time flag,
// applies to the already-running builder. Best-effort with its own deadline so a
// stuck daemon never hangs the CLI; older buildx without the flag just errors and
// is ignored.
func pruneBuildkitDaemonCache(ctx context.Context, maxBytes int64) {
	if maxBytes <= 0 {
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	_ = exec.CommandContext(pctx, "docker", "buildx", "prune",
		"--builder", imagebuild.OCIBuilderName(),
		"--max-used-space", strconv.FormatInt(maxBytes, 10),
		"--force",
	).Run()
}
