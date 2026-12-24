// Package projectlayers builds and deploys one OCI image using the agent's
// content-addressed layer protocol. The caller owns fallback policy.
package projectlayers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Options describes a resolved single-service build. CWD defaults to the
// request's project path. Builder defaults to a noninteractive image builder.
// Push.PrepareFor is set by this package for the exported image.
type Options struct {
	Builder                                *imagebuild.Builder
	Version                                *agentpb.GetAgentVersionResponse
	CWD, Platform, Dockerfile, BuilderName string
	BuildArgs                              map[string]string
	DeployEnv, UserArgs                    []string
	RestartPolicy                          *agentpb.RestartPolicy
	ReleaseID                              string
	Push                                   projectpush.Options
	Presentation                           Presentation
}

// Presentation supplies host-specific build and progress rendering.
// A zero value uses the request's progress writer and has no interactive UI.
type Presentation struct {
	Build        func(func(context.Context, io.Writer, io.Writer) error) error
	BeforePush   func(layerCount int, compressedBytes int64) projectpush.Options
	PrepareError func(error) error
	Mark         func(string)
}

// Result distinguishes a prepared image, a submitted mutation, and an
// acknowledged start. Hint can be reused after a later failure by callers
// that have determined a registry fallback is safe.
type Result struct {
	Hint                  *imagebuild.OCIReuseHint
	DiffIDs               []string
	Receipt               deploy.Receipt
	RunRequested, Started bool
	ImageBytes            int64
	BuildTime, PushTime   time.Duration
	Snapshot              projectpush.Snapshot
	PushCompleted         bool
}

// Prepare holds the OCI layout lease until every layer has been read and
// uploaded, then releases it before handing a prepared run to the host.
// On success the caller must close the returned Prepared after using it.
// The original connection always remains caller-owned.
func Prepare(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, req deploy.Request, opts Options) (*Prepared, Result, error) {
	var result Result
	if err := ctx.Err(); err != nil {
		return nil, result, err
	}
	if !req.Start {
		return nil, result, errors.New("layer delivery requires a start request")
	}
	if conn == nil || conn.ContainerService == nil {
		return nil, result, errors.New("layer delivery requires a container service")
	}
	if appCfg == nil {
		return nil, result, errors.New("layer delivery requires an application configuration")
	}
	if err := appconfig.ValidateAppID(appCfg.AppID); err != nil {
		return nil, result, err
	}
	cwd, platform, dockerfile, buildArgs := opts.CWD, opts.Platform, opts.Dockerfile, opts.BuildArgs
	if cwd == "" {
		cwd = req.ProjectPath
	}
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(platform) == "" {
		return nil, result, errors.New("project directory and platform are required")
	}
	builder := opts.Builder
	if builder == nil {
		builder = imagebuild.New()
	}
	render := opts.Presentation
	mark := render.Mark
	if mark == nil {
		mark = func(string) {}
	}
	runBuild := func(build func(context.Context, io.Writer, io.Writer) error) error {
		began := time.Now()
		defer func() { result.BuildTime += time.Since(began) }()
		if render.Build != nil {
			return render.Build(build)
		}
		out := req.Progress
		if out == nil {
			out = io.Discard
		}
		return build(ctx, out, out)
	}
	// Docker and BuildKit export into a persistent per-app OCI layout DIRECTORY.
	// Their exporters skip blobs already present there, so a warm rebuild writes
	// only changed layers instead of re-serializing the whole image. Apple
	// Container and the WENDY_CHUNK_EXPORT=tar escape hatch keep the legacy tar.
	exportMode := builder.ChunkExportPlan(opts.BuilderName)
	var layoutDir string
	if exportMode == "dir" {
		if userCache, cacheErr := os.UserCacheDir(); cacheErr == nil {
			layoutDir = imagebuild.ChunkLayoutDir(userCache, appCfg.AppID, platform)
		} else {
			exportMode = "tar"
		}
	}

	var layers []imagebuild.LocalLayer
	var imageConfig []byte
	var err error
	// Keep the latest successful read even when upload or startup fails.
	fillStats := func() {
		result.ImageBytes = imagebuild.TotalCompressedLayerBytes(layers)
	}
	if exportMode == "dir" {
		lease, err := imagebuild.AcquireOCILayoutLease(ctx, layoutDir, func() {
			builder.Notice("Waiting for another build of %s to release the build cache…", appCfg.AppID)
		})
		if err != nil {
			return nil, result, err
		}
		defer lease.Release()
		build := func(buildCtx context.Context, stream, logw io.Writer) error {
			return builder.BuildImageToOCILayoutDir(buildCtx, cwd, dockerfile, platform, buildArgs, opts.BuilderName, layoutDir, stream, logw)
		}

		// Native fast path: for a Stagefile project whose deps inputs are
		// unchanged since the layout dir's last build, rebuild only the app COPY
		// layer(s) in-process and splice them into the layout — no Docker at
		// all. Every guard failure silently falls through to buildx.
		sf, nativeEligible := imagebuild.NativeBuildEligibility(cwd, dockerfile)
		var depsHash string
		if nativeEligible {
			if h, hashErr := builder.NativeDepsHash(cwd, dockerfile, platform, imagebuild.ResolvedStagefileBackend(ctx), buildArgs, sf); hashErr == nil {
				depsHash = h
			} else {
				nativeEligible = false
			}
		}
		nativeDone := false
		if nativeEligible {
			if st, ok := imagebuild.LoadNativeState(layoutDir); ok && st.DepsHash == depsHash {
				// The native rebuild is build time too, whether or not it succeeds;
				// it bypasses runBuild's timer.
				began := time.Now()
				done, rebuildErr := imagebuild.TryNativeRebuild(layoutDir, platform, cwd, sf, st)
				result.BuildTime += time.Since(began)
				if rebuildErr == nil && done {
					nativeDone = true
					builder.Log("App layer(s) rebuilt natively (deps unchanged; container builder skipped)")
				}
			}
		}

		if nativeDone {
			mark("build (native layers)")
		} else {
			if err := runBuild(build); err != nil {
				return nil, result, err
			}
			mark("build (oci export)")
		}
		layers, imageConfig, err = imagebuild.ReadOCILayoutDirLayers(layoutDir, platform)
		if err != nil {
			// Self-heal exactly once: a corrupt or partially-written layout dir is
			// wiped and rebuilt from scratch, which is precisely the legacy cold
			// behavior. A second failure is a real bug and surfaces. The wipe also
			// removes state.json, so the native path stays off until re-adoption.
			builder.Log("OCI layout cache unreadable (%v); rebuilding it from scratch", err)
			if rmErr := os.RemoveAll(layoutDir); rmErr != nil {
				return nil, result, fmt.Errorf("resetting OCI layout cache %s: %w", layoutDir, rmErr)
			}
			nativeDone = false
			if err := runBuild(build); err != nil {
				return nil, result, err
			}
			if layers, imageConfig, err = imagebuild.ReadOCILayoutDirLayers(layoutDir, platform); err != nil {
				return nil, result, err
			}
		}
		fillStats()
		if nativeEligible && !nativeDone {
			// After a buildx build, take ownership of the app layers: replace them
			// with deterministic native rebuilds (verified against the buildx
			// layers' file sets) so every following iteration can skip buildx.
			began := time.Now()
			adopted, adoptErr := builder.AdoptNativeLayers(layoutDir, platform, cwd, sf, depsHash)
			result.BuildTime += time.Since(began)
			if adoptErr == nil && adopted {
				if layers, imageConfig, err = imagebuild.ReadOCILayoutDirLayers(layoutDir, platform); err != nil {
					return nil, result, err
				}
				fillStats()
			}
		}
		// The layout directory now holds a known-good, freshly built image —
		// record it so a chunk-diff failure below can fall back to reusing it
		// (see ociReuseHint) instead of a redundant second buildx build.
		result.Hint = &imagebuild.OCIReuseHint{LayoutDir: layoutDir, Platform: platform, ConfigDigest: imagebuild.OCIConfigDigest(imageConfig)}
		lease.MarkBuilt()

	} else {
		tmp, err := os.MkdirTemp("", "wendy-oci-*")
		if err != nil {
			return nil, result, err
		}
		defer os.RemoveAll(tmp)
		ociTar := filepath.Join(tmp, "image.tar")
		if err := runBuild(func(buildCtx context.Context, stream, logw io.Writer) error {
			return builder.BuildImageToOCILayout(buildCtx, cwd, dockerfile, platform, buildArgs, opts.BuilderName, ociTar, stream, logw)
		}); err != nil {
			return nil, result, err
		}
		mark("build (oci export)")
		layers, imageConfig, err = imagebuild.ReadOCILayoutLayers(ociTar, platform)
		if err != nil {
			return nil, result, err
		}
		fillStats()
	}
	mark("read+decompress layers")
	push := opts.Push
	if render.BeforePush != nil {
		push = render.BeforePush(len(layers), result.ImageBytes)
	}
	if opts.Version != nil {
		push.Version = opts.Version
	}
	appConfigData, err := json.Marshal(appCfg)
	if err != nil {
		return nil, result, err
	}
	imageSignature, err := ReadOptionalSignature(os.Getenv(ImageSignaturePathEnv))
	if err != nil {
		return nil, result, fmt.Errorf("reading image signature from %s: %w", ImageSignaturePathEnv, err)
	}
	imageName := strings.ToLower(appCfg.AppID) + ":latest"
	// A resumed attempt must prepare on its current channel.
	push.PrepareFor = func(cs agentpb.WendyContainerServiceClient) projectpush.PrepareFunc {
		return func(prepareCtx context.Context, headers []*agentpb.RunContainerLayerHeader) error {
			_, err := cs.PrepareImage(prepareCtx, &agentpb.RunContainerLayersRequest{
				ImageName: imageName, Layers: headers, ImageConfig: imageConfig, ImageSignature: imageSignature,
			})
			if err != nil && render.PrepareError != nil {
				return render.PrepareError(err)
			}
			return err
		}
	}
	observe := push.Observe
	push.Observe = func(snapshot projectpush.Snapshot) {
		result.Snapshot = snapshot
		if observe != nil {
			observe(snapshot)
		}
	}
	began := time.Now()
	current, headers, err := projectpush.Push(ctx, conn, layers, push)
	result.PushTime = time.Since(began)
	if err != nil {
		if current != nil && current != conn {
			_ = current.Close()
		}
		return nil, result, err
	}
	result.PushCompleted = true
	mark("chunk+query+write+prepare")
	result.DiffIDs = layerDiffIDs(headers)
	prepared := &Prepared{
		connection: current, owned: current != conn, hook: projectservices.AgentHook(appCfg),
		request: &agentpb.RunContainerLayersRequest{
			ImageName: imageName, AppName: appCfg.AppID, Layers: headers, AppConfig: appConfigData, ImageConfig: imageConfig,
			RestartPolicy: opts.RestartPolicy, UserArgs: opts.UserArgs, ImageSignature: imageSignature, Env: opts.DeployEnv,
		},
	}
	return prepared, result, nil
}

// layerDiffIDs extracts the ordered uncompressed diff IDs from the reassembly
// headers that were deployed, for recording in the deploy fingerprint. Each
// header's DiffId is the same content identity QueryLayers reports, so the next
// run can verify the device still holds every layer before skipping (WDY-1824).
func layerDiffIDs(headers []*agentpb.RunContainerLayerHeader) []string {
	ids := make([]string, 0, len(headers))
	for _, h := range headers {
		if id := h.GetDiffId(); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
