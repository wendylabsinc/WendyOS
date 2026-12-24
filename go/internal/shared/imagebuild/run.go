package imagebuild

import (
	"context"
	"fmt"

	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

func PostStartAgentHook(appCfg *appconfig.AppConfig) string {
	if appCfg == nil || appCfg.Hooks == nil || appCfg.Hooks.PostStart == nil {
		return ""
	}
	return appCfg.Hooks.PostStart.Agent
}

// RegistryPushWouldUseDocker reports whether the registry-push fallback in
// runWithAgent would end up building with the Docker builder — mirroring,
// without any side effects, the precedence buildAndPushImageForAgent applies:
// an explicit --builder wins outright, otherwise the macOS Apple Container
// auto-attempt (shouldAutoAttemptAppleContainerBuilder) is tried before
// Docker. The chunk-diff deploy's reusable OCI layout (ociReuseHint) was only
// ever built with Docker/buildx (chunkExportPlan), so reusing it for the
// fallback is only valid when this also resolves to Docker — otherwise the
// fallback may legitimately want a different builder and reuse must not
// short-circuit that choice.
func (builderHost *Builder) RegistryPushWouldUseDocker(builder string) bool {
	if ImageBuilderWasExplicit(builder) {
		normalized, err := builderHost.Normalize(builder)
		return err == nil && normalized == ImageBuilderDocker
	}
	return !ShouldAutoAttemptAppleContainerBuilder()
}

// TryPushExistingOCILayout pushes the image hint already points at straight
// to the device's registry, without invoking docker/buildx again. It is the
// registry-push fallback's fast path when the preceding chunk-diff attempt
// already built this exact image (see ociReuseHint's doc comment for why the
// content is guaranteed identical). Any error here should be treated as
// "reuse didn't work" by the caller, which then falls back to the normal
// rebuild — this function never leaves the deploy worse off than skipping it
// entirely would have.
func (builderHost *Builder) TryPushExistingOCILayout(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, hint *OCIReuseHint, repo string) error {
	// deployByChunkDiff released the layout lock after its chunk push, so hold
	// it again for this push and refuse content another run has rebuilt since.
	lease, err := AcquireOCILayoutLease(ctx, hint.LayoutDir, func() {
		builderHost.Notice("Waiting for another wendy run of %s to release the build cache…", repo)
	})
	if err != nil {
		return err
	}
	defer lease.Release()
	if err := hint.verify(); err != nil {
		return err
	}

	// The OCI pusher runs on the host, not inside BuildKit's VM. Resolve a
	// host-reachable address (and terminate device mTLS on a loopback proxy when
	// required) instead of using host.docker.internal, which is only meaningful
	// from inside the builder container.
	registryAddr, useMTLS, cleanup, dialErr, err := builderHost.ResolveRegistryForSwiftAgent(ctx, conn, regPort)
	if err != nil {
		return fmt.Errorf("resolving device registry: %w", err)
	}
	defer cleanup()

	if err := builderHost.PushOCILayoutToRegistry(ctx, hint.LayoutDir, hint.Platform, registryAddr, repo, useMTLS); err != nil {
		if dialErr != nil {
			if de := dialErr(); IsDialRefused(de) {
				return fmt.Errorf("device registry unreachable: %w", de)
			}
		}
		return err
	}
	return nil
}

// PhaseTimer returns a closure that logs the elapsed time since the previous
// call to stderr, but only when WENDY_TIMING is set. It is a lightweight
// diagnostic for finding where wall-clock time goes in the deploy path.
func PhaseTimer() func(label string) {
	if os.Getenv("WENDY_TIMING") == "" {
		return func(string) {}
	}
	last := time.Now()
	return func(label string) {
		now := time.Now()
		fmt.Fprintf(terminaloutput.Stderr, "[timing] %-26s %s\n", label, now.Sub(last).Round(time.Millisecond))
		last = now
	}
}

// OCIReuseHint carries the on-disk location of the OCI-layout image the
// chunk-diff deploy just built, so a registry-push fallback triggered by a
// LATER failure (e.g. the device rejecting chunk-diff entirely) can push that
// exact content straight to the registry via pushOCILayoutToRegistry instead
// of re-running buildx from scratch — the two builds are otherwise given the
// same Dockerfile, build-args, and platform, so the content would be
// identical anyway. Non-nil only when the "dir" export plan was used (see
// chunkExportPlan) and the build succeeded and was read back successfully:
// nil for the "tar" export plan (whose temp directory is removed before the
// caller could reuse it) and whenever the build/read itself failed.
//
// configDigest (ociConfigDigest of the image config read back after the build)
// pins the hint to THIS run's build: the layout lock is released after the
// chunk push, so another `wendy run` of the app may rebuild the directory
// before a fallback reuses it.
type OCIReuseHint struct {
	LayoutDir    string
	Platform     string
	ConfigDigest string
}

// verify re-reads the layout and fails when it no longer holds the image this
// run built. The caller must hold the layout lock.
func (h *OCIReuseHint) verify() error {
	_, config, err := ReadOCILayoutDirLayers(h.LayoutDir, h.Platform)
	if err != nil {
		return fmt.Errorf("re-reading the built image: %w", err)
	}
	if OCIConfigDigest(config) != h.ConfigDigest {
		return fmt.Errorf("the build cache was rebuilt by another wendy run since this run built it")
	}
	return nil
}
