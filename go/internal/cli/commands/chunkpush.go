package commands

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type imagePrepareFunc = projectpush.PrepareFunc

var blocksChunkPrepareFallback = projectpush.BlocksPrepareFallback
var chunkUploadTuning = projectpush.Tuning

// pushLayersByChunks implements chunk-diff layer push for a set of OCI layers,
// processing up to maxConcurrentLayerPush layers concurrently. For each layer it:
//  1. Resolves the chunk manifest (DiffID, size, ordered chunk hashes) from the
//     on-disk manifest cache when the layer's compressed digest is known,
//     otherwise decompresses (to a temp file) and CDC-chunks the raw tar and
//     caches the result.
//  2. Queries the device for which chunk hashes are missing.
//  3. Streams only the missing chunk bytes via WriteChunks — decompressing the
//     layer at this point if the cache hit let us skip it earlier.
//  4. Produces one RunContainerLayerHeader per layer (COMPRESSION_NONE, carrying
//     the full ordered chunk manifest), in the original layer order.
//
// The common case — an unchanged layer whose chunks the device already has —
// resolves from cache and finds nothing missing, so the layer is never
// decompressed or re-chunked. A layer the device already holds in full (reported
// by the QueryLayers pre-check) is skipped entirely: it is never decompressed,
// chunked, or transferred.
func pushLayersByChunks(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer) ([]*agentpb.RunContainerLayerHeader, error) {
	return pushLayersByChunksWithPrepare(ctx, cs, layers, nil)
}

// pushLayersByChunksWithPrepare resolves every layer manifest first, then runs
// prepare concurrently with missing-chunk upload. The short resolution barrier
// is necessary because the agent must authenticate the image config (which
// binds the ordered diff IDs) and know each layer's chunk set before it can
// safely create persistent snapshots.
func pushLayersByChunksWithPrepare(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc) ([]*agentpb.RunContainerLayerHeader, error) {
	return pushLayersByChunksWithPrepareOutput(ctx, cs, layers, prepare, nil)
}

// pushLayersByChunksWithPrepareOutput is the writer-aware form used while a
// live build renderer owns the terminal. Status goes through output instead of
// printing over Bubble Tea's frame. A nil output preserves the ordinary CLI
// behavior for callers without a live renderer.
func pushLayersByChunksWithPrepareOutput(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, output io.Writer) ([]*agentpb.RunContainerLayerHeader, error) {
	return pushLayersByChunksWithPrepareMode(ctx, cs, layers, prepare, output, false, nil, gzipChunkUploadConfig)
}

// pushLayersByChunksWithStrictPrepareOutput is for callers, such as Compose,
// that will create a container by image name after this function returns. They
// cannot use the single-container path's lenient "finish during RunContainer"
// behavior: PrepareImage must have registered the named image first.
func pushLayersByChunksWithStrictPrepareOutput(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, output io.Writer, cfg chunkUploadConfig) ([]*agentpb.RunContainerLayerHeader, error) {
	return pushLayersByChunksWithPrepareMode(ctx, cs, layers, prepare, output, true, nil, cfg)
}

// pushLayersByChunksWithPrepareMode is the full-parameter core. prog, when
// non-nil, is the single-service live-progress aggregator (WDY-2431/2433):
// it receives layer counts, per-layer chunk plans, and sent-byte updates so
// the interactive bar / plain heartbeat can render the push. Compose callers
// pass nil prog and get their progress through output's optional
// chunk*ProgressWriter interfaces instead; both sinks are nil-safe.
func pushLayersByChunksWithPrepareMode(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, output io.Writer, strictPrepare bool, prog *chunkPushProgress, cfg chunkUploadConfig) ([]*agentpb.RunContainerLayerHeader, error) {
	headers, err := pushLayersByChunksWithPrepareModeAndCache(ctx, cs, layers, prepare, output, strictPrepare, prog, loadManifestCache, cfg)
	return headers, classifyCommandError(errTransferFailed, err)
}

// pushLayersByChunksWithPrepareModeAndCache is split from the public call path
// so tests can control cache-read timing without touching the process-global
// cache directory. Cache reads are metadata-only: a miss never decompresses or
// chunks a layer until QueryLayers has confirmed that the full layer is absent.
func pushLayersByChunksWithPrepareModeAndCache(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, output io.Writer, strictPrepare bool, prog *chunkPushProgress, loadCache func(string) (*cachedManifest, bool), cfg chunkUploadConfig) ([]*agentpb.RunContainerLayerHeader, error) {

	opts := projectpush.UploadOptions{
		Config: cfg.shared(), Output: output, StrictPrepare: strictPrepare, Cache: projectpush.Cache(manifestCacheTestDir), LoadCache: loadCache,
		OnTransfer: func() { logChunkUploadTuning(cfg) },
	}
	if prog != nil {
		opts.Progress = prog.Progress
	}
	if storage, ok := deviceStorageFor(ctx); ok {
		opts.CheckSpace = func(need int64) (string, error) {
			if err := deviceImageSpaceError(storage, need); err != nil {
				return "", err
			}
			return deviceImageSpaceWarning(storage, need), nil
		}
	}
	if output != nil || !buildProgressInteractive() {
		opts.Logf = func(format string, args ...any) { chunkPushLogln(output, format, args...) }
		if !isRobotTour(ctx) {
			opts.Reused = func(skipped, pending int) {
				chunkPushLogln(output, "Reusing %s layer(s) already on device; chunking %s.", tui.Value(fmt.Sprintf("%d", skipped)), tui.Value(fmt.Sprintf("%d", pending)))
			}
		}
	}
	return projectpush.Upload(ctx, cs, layers, prepare, opts)
}
func chunkPushLogln(output io.Writer, format string, args ...any) {
	if output == nil {
		cliLogln(format, args...)
		return
	}
	fmt.Fprintln(output, cliStyle.Render(fmt.Sprintf(format, args...)))
}

// logChunkUploadTuning prints the effective streams/batch settings once per
// push, through the same [timing] line phaseTimer prints elsewhere in this
// package, so a developer running WENDY_TIMING=1 can see what a benchmark run
// actually measured instead of assuming the defaults or an out-of-range knob.
func logChunkUploadTuning(cfg chunkUploadConfig) {
	streams, batch := chunkUploadTuning()
	imagebuild.PhaseTimer()(fmt.Sprintf("chunk upload tuning: %d streams x %d chunks/batch, %s", streams, batch, cfg.describe()))
}

func pushLayerByChunks(ctx context.Context, cs agentpb.WendyContainerServiceClient, l imagebuild.LocalLayer) (*agentpb.RunContainerLayerHeader, error) {
	return projectpush.Cache(manifestCacheTestDir).PushLayer(ctx, cs, l)
}
