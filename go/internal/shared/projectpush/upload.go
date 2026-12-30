package projectpush

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunk"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxConcurrentLayerPush bounds how many layers are decompressed, chunked, and
// streamed at once. It overlaps the CPU-bound work of one layer with another's
// QueryChunks/WriteChunks network round-trips. Each in-flight layer spills its
// uncompressed tar to a temp file (not RAM), so the cap mainly bounds transient
// chunking buffers rather than whole layers. Chunking within a single layer is
// already parallelized across cores (chunk.ChunkReaderAt), so this need not
// equal the core count.
const maxConcurrentLayerPush = 4

// chunkTransferProgressWriter is implemented by interactive build output
// adapters that can display chunk-upload bytes directly. Keeping this as an
// optional extension of io.Writer preserves quiet and non-interactive callers.
type chunkTransferProgressWriter interface {
	ReportChunkTransfer(current, total int64, rate float64)
}

type chunkIndexProgressWriter interface {
	ReportChunkIndex(current, total int64, rate float64, done bool)
}

type imagePreparationProgressWriter interface {
	ReportImagePreparation()
}

type chunkTransferProgress struct {
	mu       sync.Mutex
	reporter chunkTransferProgressWriter
	current  int64
	total    int64
	started  time.Time
	last     time.Time
}

type chunkIndexProgress struct {
	mu       sync.Mutex
	reporter chunkIndexProgressWriter
	current  int64
	total    int64
	unknown  int
	started  time.Time
	last     time.Time
}

func newChunkIndexProgress(output io.Writer) *chunkIndexProgress {
	reporter, _ := output.(chunkIndexProgressWriter)
	return &chunkIndexProgress{reporter: reporter}
}

func (p *chunkIndexProgress) addProcessed(n int64) {
	if p == nil || p.reporter == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.started.IsZero() {
		p.started = now
	}
	p.current += n
	p.reportLocked(now, false)
}

// startLayer registers a layer before indexing begins. Cache-hit manifests know
// their uncompressed size up front; cache misses do not, so the aggregate total
// remains undisclosed until every unknown-size layer has finished. This avoids
// displaying impossible counters such as 5.0GB/1.3GB while parallel layers are
// still discovering their raw sizes.
func (p *chunkIndexProgress) startLayer(knownSize int64) {
	if p == nil || p.reporter == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started.IsZero() {
		p.started = time.Now()
	}
	if knownSize > 0 {
		p.total += knownSize
	} else {
		p.unknown++
	}
	p.reportLocked(time.Now(), true)
}

// finishLayer replaces the size reserved by startLayer with the actual raw
// size. For an initially unknown layer this is the point at which its bytes can
// safely contribute to the displayed denominator.
func (p *chunkIndexProgress) finishLayer(knownSize, actualSize int64) {
	if p == nil || p.reporter == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if knownSize > 0 {
		p.total += actualSize - knownSize
	} else {
		if p.unknown > 0 {
			p.unknown--
		}
		p.total += actualSize
	}
	p.reportLocked(time.Now(), true)
}

func (p *chunkIndexProgress) abortLayer(knownSize int64) {
	if p == nil || p.reporter == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if knownSize > 0 {
		p.total -= knownSize
	} else if p.unknown > 0 {
		p.unknown--
	}
}

func (p *chunkIndexProgress) reportLocked(now time.Time, force bool) {
	const interval = 100 * time.Millisecond
	if !force && !p.last.IsZero() && now.Sub(p.last) < interval {
		return
	}
	p.last = now
	rate := float64(0)
	if elapsed := now.Sub(p.started).Seconds(); elapsed > 0 {
		rate = float64(p.current) / elapsed
	}
	total := p.total
	if p.unknown > 0 || p.current > total {
		total = 0
	}
	p.reporter.ReportChunkIndex(p.current, total, rate, false)
}

func (p *chunkIndexProgress) finish() {
	if p == nil || p.reporter == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	rate := float64(0)
	if elapsed := now.Sub(p.started).Seconds(); elapsed > 0 {
		rate = float64(p.current) / elapsed
	}
	total := p.total
	if p.unknown > 0 || p.current > total {
		total = 0
	}
	p.reporter.ReportChunkIndex(p.current, total, rate, true)
}

func newChunkTransferProgress(output io.Writer) *chunkTransferProgress {
	reporter, _ := output.(chunkTransferProgressWriter)
	return &chunkTransferProgress{reporter: reporter}
}

func (p *chunkTransferProgress) addTotal(n int64) {
	if p == nil || p.reporter == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started.IsZero() {
		p.started = time.Now()
	}
	p.total += n
	p.reportLocked(time.Now(), true)
}

func (p *chunkTransferProgress) addSent(n int64) {
	if p == nil || p.reporter == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.started.IsZero() {
		p.started = now
	}
	p.current += n
	p.reportLocked(now, p.current >= p.total)
}

func (p *chunkTransferProgress) reportLocked(now time.Time, force bool) {
	const interval = 100 * time.Millisecond
	if !force && !p.last.IsZero() && now.Sub(p.last) < interval {
		return
	}
	p.last = now
	rate := float64(0)
	if elapsed := now.Sub(p.started).Seconds(); elapsed > 0 {
		rate = float64(p.current) / elapsed
	}
	p.reporter.ReportChunkTransfer(p.current, p.total, rate)
}

var errMissingPrepare = errors.New("strict image preparation requires a prepare operation")

// PrepareFunc starts an authenticated device-side preparation using the
// complete ordered layer manifests. It is invoked after manifest resolution
// but before any missing chunk upload, and is expected to block until the
// preparation is complete (or the context is cancelled).
type PrepareFunc func(context.Context, []*agentpb.RunContainerLayerHeader) error

// BlocksPrepareFallback marks integrity and identity failures that must
// not be retried through a transport with a different trust boundary.
func BlocksPrepareFallback(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.FailedPrecondition, codes.DataLoss,
		codes.PermissionDenied, codes.Unauthenticated:
		return true
	default:
		return false
	}
}

type cachedManifestResult struct {
	manifest *Manifest
	found    bool
}

// UploadOptions controls one attempt. Output can optionally implement the
// ReportChunkIndex, ReportChunkTransfer and ReportImagePreparation methods.
type UploadOptions struct {
	Config        Config
	StrictPrepare bool
	Progress      *Progress
	Output        io.Writer
	Cache         Cache
	LoadCache     func(string) (*Manifest, bool)
	CheckSpace    func(int64) (string, error)
	Logf          func(string, ...any)
	Reused        func(int, int)
	OnTransfer    func()
}

// Upload resolves manifests, queries existing content, and streams only missing
// chunks. Prepare runs concurrently with the transfers once manifests are known.
func Upload(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []Layer, prepare PrepareFunc, opts UploadOptions) ([]*agentpb.RunContainerLayerHeader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cs == nil {
		return nil, errors.New("missing container service")
	}
	if opts.StrictPrepare && prepare == nil {
		return nil, errMissingPrepare
	}
	output, strictPrepare, prog, cfg := opts.Output, opts.StrictPrepare, opts.Progress, opts.Config
	loadCache := opts.LoadCache
	if loadCache == nil {
		loadCache = opts.Cache.Load
	}
	headers := make([]*agentpb.RunContainerLayerHeader, len(layers))

	// Start both remote preflight queries and local manifest-cache reads together.
	// QueryChunks is the authoritative capability check: an old agent's
	// Unimplemented error still bubbles up and triggers the registry fallback.
	// QueryLayers remains optional and fails closed to chunking every layer.
	// Only cache metadata is touched here; expensive decompression stays behind
	// the layer-presence result below.
	var (
		present   map[string]int64
		preloaded = make([]cachedManifestResult, len(layers))
	)
	preflightCtx, cancelPreflight := context.WithCancel(ctx)
	defer cancelPreflight()
	capabilityDone := make(chan error, 1)
	go func() {
		_, err := cs.QueryChunks(preflightCtx, &agentpb.QueryChunksRequest{})
		capabilityDone <- err
	}()
	layersDone := make(chan map[string]int64, 1)
	go func() {
		layersDone <- queryPresentLayers(preflightCtx, cs, layers, opts)
	}()
	cacheDone := make(chan struct{})
	go func() {
		defer close(cacheDone)
		var cacheGroup errgroup.Group
		cacheGroup.SetLimit(maxConcurrentLayerPush)
		for i, l := range layers {
			i, digest := i, l.Digest
			cacheGroup.Go(func() error {
				if preflightCtx.Err() != nil {
					return nil
				}
				preloaded[i].manifest, preloaded[i].found = loadCache(digest)
				return nil
			})
		}
		_ = cacheGroup.Wait()
	}()
	if err := <-capabilityDone; err != nil {
		cancelPreflight()
		<-cacheDone
		return nil, err
	}
	<-cacheDone
	present = <-layersDone

	// Build the present-layer headers up front and collect the indices that still
	// need a chunk-diff push. A present-layer header carries no chunk hashes, so
	// the agent skips reassembly and reuses the blob already in its content store.
	// We trust that blob for the rest of the deploy: unlike the always-send-chunks
	// path (where QueryChunks would re-report bytes the device lost mid-deploy),
	// nothing re-sends a skipped layer. The window is safe in practice — the blob
	// stays referenced by the app's current image until this deploy replaces it,
	// so containerd GC will not reclaim it underneath us.
	var toPush []int
	skipped := 0
	for i, l := range layers {
		if l.DiffID != "" {
			if size, ok := present[l.DiffID]; ok {
				headers[i] = &agentpb.RunContainerLayerHeader{
					Digest:      l.DiffID,
					DiffId:      l.DiffID,
					Size:        size,
					Compression: agentpb.RunContainerLayerHeader_COMPRESSION_NONE,
				}
				skipped++
				continue
			}
		}
		toPush = append(toPush, i)
	}
	// Check the layers the device lacks against its free space before any of
	// them is chunked or sent.
	if opts.CheckSpace != nil {
		missing := make([]Layer, 0, len(toPush))
		for _, i := range toPush {
			missing = append(missing, layers[i])
		}
		need := TotalCompressedBytes(missing)
		warning, err := opts.CheckSpace(need)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			// A live progress display prints the warning once it is done
			// (pushLayersWithProgress); writing it now would garble the display.
			if prog != nil {
				prog.Warn(warning)
			} else {
				opts.logf("Warning: %s", warning)
			}
		}
	}
	if skipped > 0 && opts.Reused != nil {
		opts.Reused(skipped, len(toPush))
	}
	prog.SetLayerCounts(len(layers), skipped)
	limit := maxConcurrentLayerPush
	if n := runtime.GOMAXPROCS(0); n < limit {
		limit = n
	}
	if limit > len(toPush) {
		limit = len(toPush)
	}
	if limit < 1 {
		limit = 1
	}

	resolved := make([]*resolvedChunkLayer, len(layers))
	indexProgress := newChunkIndexProgress(output)
	transferProgress := newChunkTransferProgress(output)
	defer func() {
		for _, r := range resolved {
			if r != nil {
				r.close()
			}
		}
	}()
	var resolveGroup errgroup.Group
	resolveGroup.SetLimit(limit)
	for _, idx := range toPush {
		idx, l := idx, layers[idx]
		resolveGroup.Go(func() error {
			r, err := resolveChunkLayerWithCache(l, indexProgress, preloaded[idx], opts.Cache)
			if err != nil {
				return err
			}
			resolved[idx] = r
			headers[idx] = r.header // distinct index per goroutine — preserves layer order
			return nil
		})
	}
	if err := resolveGroup.Wait(); err != nil {
		return nil, err
	}
	prepareCtx, cancelPrepare := context.WithCancel(ctx)
	defer cancelPrepare()
	// The cause tells a watchdog cancellation (chunkupload.ErrStalled) apart
	// from a strict-prepare rejection or the caller's own cancellation.
	uploadCtx, cancelUpload := context.WithCancelCause(ctx)
	defer cancelUpload(nil)
	var prepareDone chan error
	if prepare != nil {
		prepareDone = make(chan error, 1)
		go func() {
			err := prepare(prepareCtx, headers)
			prepareDone <- err
			// Compose cannot complete without strict preparation. Stop sending
			// chunks as soon as an old or unhealthy agent rejects PrepareImage;
			// otherwise we upload the entire delta before discovering the error
			// and then upload the full image again through the registry fallback.
			if strictPrepare && err != nil {
				cancelUpload(nil)
			}
		}()
	}

	// Uncompressed uploads get a stall watchdog. #1765 wedged a USB-NCM link on
	// particular raw payloads, and this link's 15-minute keepalive would take
	// that long to notice. The watchdog counts only time with a stream open,
	// so lazy decompression and QueryChunks never look like a stall.
	var activity *chunkupload.Activity
	if len(toPush) > 0 {
		if opts.OnTransfer != nil {
			opts.OnTransfer()
		}
		if cfg.Compressor == "" && cfg.StallTimeout > 0 {
			activity = &chunkupload.Activity{}
			stop := chunkupload.Watch(activity, cfg.StallTimeout, cancelUpload)
			defer stop()
		}
	}
	uploadGroup, uploadGroupCtx := errgroup.WithContext(uploadCtx)
	uploadGroup.SetLimit(limit)
	for _, idx := range toPush {
		r := resolved[idx]
		uploadGroup.Go(func() error {
			return r.upload(uploadGroupCtx, cs, indexProgress, transferProgress, prog, cfg.Compressor, activity)
		})
	}
	uploadErr := uploadGroup.Wait()
	indexProgress.finish()
	// Once the watchdog fires, every stream and QueryChunks fails with a bare
	// cancellation; report the cause so the resume loop can fall back to gzip.
	if uploadErr != nil && errors.Is(context.Cause(uploadCtx), chunkupload.ErrStalled) {
		uploadErr = fmt.Errorf("no chunk upload progress for %s: %w", cfg.StallTimeout, chunkupload.ErrStalled)
	}
	if uploadErr != nil {
		cancelPrepare()
		if prepareDone != nil {
			// A strict-prepare rejection is normally more specific than the
			// upload error and takes priority. But when the upload stalled,
			// cancelPrepare() above is exactly what makes prepare return
			// (the agent's PrepareImage blocks on its own layer-chunk waits,
			// so it is still running when the watchdog fires); the agent then
			// reports its own cancellation as a bare Canceled status, which
			// must not stand in for — and hide — the real ErrStalled cause.
			if prepareErr := <-prepareDone; strictPrepare && prepareErr != nil && !errors.Is(uploadErr, chunkupload.ErrStalled) {
				var cloudPrepare interface{ ImagePreparationFailure() }
				if errors.As(prepareErr, &cloudPrepare) &&
					(errors.Is(prepareErr, context.Canceled) || status.Code(prepareErr) == codes.Canceled || status.Code(prepareErr) == codes.Unavailable) && deploy.TransportDrop(uploadErr) {
					// A dropped connection can also cancel preparation or make
					// it unavailable. Keep the independently failed upload's cause.
					return nil, uploadErr
				}
				return nil, prepareErr
			}
		}
		return nil, uploadErr
	}

	prog.UploadFinished()

	if prepareDone == nil {
		prog.PrepareFinished()
	} else {
		var prepareErr error
		select {
		case prepareErr = <-prepareDone:
			// Preparation already finished while chunks were uploading.
		default:
			if reporter, ok := output.(imagePreparationProgressWriter); ok {
				reporter.ReportImagePreparation()
			}
			prepareErr = <-prepareDone
		}
		if prepareErr == nil {
			prog.PrepareFinished()
		} else {
			// A failed or cancelled preparation prepared nothing, so the push
			// reports no device time for it.
			prog.PrepareFailed()
		}
		if err := prepareErr; err != nil {
			if strictPrepare {
				return nil, err
			}
			switch status.Code(err) {
			case codes.InvalidArgument, codes.FailedPrecondition, codes.DataLoss, codes.PermissionDenied, codes.Unauthenticated:
				// Security failures must not silently fall through to the registry
				// path, which has a different trust boundary.
				return nil, err
			case codes.Unimplemented:
				// Older agents use the existing RunContainer assembly/unpack path.
			default:
				// Preparation is an optimization. RunContainer repeats all work
				// idempotently and remains the authoritative error path.
				opts.logf("Image prewarming unavailable (%v); finishing during start.", err)
			}
		}
	}
	return headers, nil
}

// queryPresentLayers asks the device which of these layers it already has, keyed
// by diff ID, returning each present diff ID's uncompressed size. Layers with no
// known diff ID are not queried. The pre-check is a pure optimization: an agent
// too old to implement QueryLayers (Unimplemented), or any query error, yields a
// nil map so the caller chunks every layer as before.
func queryPresentLayers(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []Layer, opts UploadOptions) map[string]int64 {
	diffIDs := make([]string, 0, len(layers))
	for _, l := range layers {
		if l.DiffID != "" {
			diffIDs = append(diffIDs, l.DiffID)
		}
	}
	if len(diffIDs) == 0 {
		return nil
	}
	resp, err := cs.QueryLayers(ctx, &agentpb.QueryLayersRequest{DiffIds: diffIDs})
	if err != nil {
		if ctx.Err() == nil && status.Code(err) != codes.Unimplemented {
			// The agent supports chunk-diff (the probe succeeded) but the layer
			// pre-check failed for another reason; chunk everything rather than
			// abort the deploy over a missed optimization.
			opts.logf("Layer pre-check unavailable (%v); chunking all layers.", err)
		}
		return nil
	}
	out := make(map[string]int64, len(resp.GetPresent()))
	for _, p := range resp.GetPresent() {
		out[p.GetDiffId()] = p.GetSize()
	}
	return out
}

func (opts UploadOptions) logf(format string, args ...any) {
	if opts.Logf != nil {
		opts.Logf(format, args...)
	}
}

// resolvedChunkLayer retains a single layer and its
// reassembly header. The uncompressed tar is spilled to a temp file rather than
// held in RAM; missing chunk bytes are read back from it on demand.
type resolvedChunkLayer struct {
	l      Layer
	header *agentpb.RunContainerLayerHeader
	dl     *decompressedLayer
	refs   []chunk.Ref
}

func (r *resolvedChunkLayer) close() {
	if r.dl != nil {
		r.dl.Close()
		r.dl = nil
	}
}

// ensureDecompressed materializes and chunks a cache-hit layer only when the
// device reports missing chunk bytes. Cache misses already did this during
// manifest resolution and retain the temporary file through upload.
func (r *resolvedChunkLayer) ensureDecompressed(progress *chunkIndexProgress) error {
	if r.dl != nil {
		return nil
	}
	knownSize := r.header.GetSize()
	progress.startLayer(knownSize)
	finished := false
	defer func() {
		if !finished {
			progress.abortLayer(knownSize)
		}
	}()
	var lastCompleted int64
	d, refs, err := decompressAndChunkLayerToTemp(r.l, func(completed int64) {
		progress.addProcessed(completed - lastCompleted)
		lastCompleted = completed
	})
	if err != nil {
		return err
	}
	progress.finishLayer(knownSize, d.size)
	finished = true
	// A cache entry is accepted only for the current chunk algorithm version,
	// so deterministic re-chunking must reproduce its identity and shape.
	if got := d.diffID; got != r.header.GetDiffId() {
		d.Close()
		return fmt.Errorf("cached layer diff ID changed: got %s, want %s", got, r.header.GetDiffId())
	}
	if len(refs) != len(r.header.GetChunkHashes()) {
		d.Close()
		return fmt.Errorf("cached layer chunk count changed: got %d, want %d", len(refs), len(r.header.GetChunkHashes()))
	}
	r.dl, r.refs = d, refs
	return nil
}

func resolveChunkLayerWithCache(l Layer, progress *chunkIndexProgress, cached cachedManifestResult, cache Cache) (*resolvedChunkLayer, error) {
	var (
		diffID        string
		size          int64
		orderedHashes [][]byte           // ordered raw 32-byte hashes, for the manifest + QueryChunks
		dl            *decompressedLayer // file-backed tar; populated only when we must produce chunk bytes
		refs          []chunk.Ref        // chunk offsets into dl; populated alongside dl
	)

	// decompressAndChunk streams the layer to a temp file and chunks it in the
	// same pass, filling dl/refs/diffID/size. Both entry points run the
	// identical region+FastCDC algorithm, so these hashes match the device's.
	decompressAndChunk := func() error {
		progress.startLayer(0)
		finished := false
		defer func() {
			if !finished {
				progress.abortLayer(0)
			}
		}()
		var lastCompleted int64
		d, r, err := decompressAndChunkLayerToTemp(l, func(completed int64) {
			progress.addProcessed(completed - lastCompleted)
			lastCompleted = completed
		})
		if err != nil {
			return err
		}
		dl = d
		progress.finishLayer(0, d.size)
		finished = true
		refs, diffID, size = r, d.diffID, d.size
		return nil
	}

	if cached.found {
		diffID, size, orderedHashes = cached.manifest.DiffID, cached.manifest.Size, cached.manifest.Hashes
	} else {
		if err := decompressAndChunk(); err != nil {
			return nil, err
		}
		orderedHashes = make([][]byte, len(refs))
		for i, rf := range refs {
			h := rf.Hash // copy to avoid aliasing the loop variable
			orderedHashes[i] = h[:]
		}
		cache.Save(l.Digest, &Manifest{DiffID: diffID, Size: size, Hashes: orderedHashes})
	}

	return &resolvedChunkLayer{
		l: l,
		header: &agentpb.RunContainerLayerHeader{
			Digest:      diffID,
			DiffId:      diffID,
			Size:        size,
			Compression: agentpb.RunContainerLayerHeader_COMPRESSION_NONE,
			ChunkHashes: orderedHashes,
		},
		dl:   dl,
		refs: refs,
	}, nil
}

func (r *resolvedChunkLayer) upload(ctx context.Context, cs agentpb.WendyContainerServiceClient, indexProgress *chunkIndexProgress, transferProgress *chunkTransferProgress, prog *Progress, compressor string, activity *chunkupload.Activity) error {
	orderedHashes := r.header.GetChunkHashes()
	qresp, err := cs.QueryChunks(ctx, &agentpb.QueryChunksRequest{ChunkHashes: orderedHashes})
	if err != nil {
		return fmt.Errorf("querying missing chunks for layer %s: %w", r.header.GetDiffId(), err)
	}
	unique := make(map[[32]byte]bool, len(orderedHashes))
	for _, hb := range orderedHashes {
		var h [32]byte
		copy(h[:], hb)
		unique[h] = true
	}
	missing := make(map[[32]byte]bool, len(qresp.GetMissingHashes()))
	for _, hb := range qresp.GetMissingHashes() {
		var h [32]byte
		copy(h[:], hb)
		missing[h] = true
	}

	if len(missing) == 0 {
		prog.LayerPlanned(len(unique), 0, 0)
		return nil
	}
	// The device needs some chunks, so we must produce their bytes. If a
	// cache hit let us skip decompression above, do it now. Re-chunking here
	// reproduces the exact hashes in `missing` only because chunking is
	// deterministic and loadManifestCache rejects manifests from a different
	// AlgoVersion — so the cached hashes always match what ChunkReaderAt emits.
	if err := r.ensureDecompressed(indexProgress); err != nil {
		return err
	}
	plan, missingBytes := chunkupload.Plan(r.refs, missing)
	transferProgress.addTotal(missingBytes)
	prog.LayerPlanned(len(unique), len(missing), missingBytes)
	streams, batch := Tuning()
	return chunkupload.Upload(ctx, cs, r.dl.f, plan, chunkupload.Options{
		Layer:       r.header.GetDiffId(),
		BatchChunks: batch,
		Streams:     streams,
		// Config chooses gzip or none per link and device; see
		// chooseChunkUploadConfig.
		Compressor: compressor,
		Activity:   activity,
		OnSent: func(n int) {
			prog.ChunkSent(n)
			transferProgress.addSent(int64(n))
		},
	})
}

// Tuning returns the stream and batch sizes for chunk uploads.
// WENDY_CHUNK_UPLOAD_STREAMS and WENDY_CHUNK_UPLOAD_BATCH are developer
// knobs, documented in DEVELOPMENT.md next to WENDY_TIMING, for measuring the
// transport on new hosts, links and devices; unset or out-of-range values
// keep the defaults. The streams range is clamped to what upload.go's
// process-wide cap (chunkupload.maxConcurrentStreams, currently 8) can
// actually honor — a higher value would silently behave as 8 anyway, and a
// benchmark that doesn't know that would report a setting it never measured.
func Tuning() (streams, batch int) {
	return envIntInRange("WENDY_CHUNK_UPLOAD_STREAMS", chunkupload.DefaultStreams, 1, 8),
		envIntInRange("WENDY_CHUNK_UPLOAD_BATCH", chunkupload.DefaultBatchChunks, 1, 4096)
}

// envIntInRange parses the integer environment variable key, returning
// fallback when it is unset, malformed, or outside [lo, hi].
func envIntInRange(key string, fallback, lo, hi int) int {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil || v < lo || v > hi {
		return fallback
	}
	return v
}

// PushLayer uploads one layer using gzip without a layer-presence preflight.
func (cache Cache) PushLayer(ctx context.Context, cs agentpb.WendyContainerServiceClient, l Layer) (*agentpb.RunContainerLayerHeader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cs == nil {
		return nil, errors.New("missing container service")
	}
	m, ok := cache.Load(l.Digest)
	r, err := resolveChunkLayerWithCache(l, nil, cachedManifestResult{manifest: m, found: ok}, cache)
	if err != nil {
		return nil, err
	}
	defer r.close()
	if err := r.upload(ctx, cs, nil, nil, nil, chunkupload.Gzip, nil); err != nil {
		return nil, err
	}
	return r.header, nil
}
