package commands

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// isStagefileLockName reports whether name is the lockfile of some Stagefile in
// the family — a build artifact the compiler maintains, not a project source.
func isStagefileLockName(name string) bool {
	return stagefile.IsLockName(name)
}

var buildDockerProjectWithDocker = buildDockerProject

func builderError(builder string, err error) error {
	switch {
	case errors.Is(err, buildpreflight.ErrInvalidBuilder):
		return markUsage(commandErrorf(errConfigInvalid, "invalid value %q for --builder: must be one of docker, apple-container, or buildkit", builder))
	case errors.Is(err, buildpreflight.ErrBuilderUnavailable):
		return classifyCommandError(errBuilderUnavailable, err)
	default:
		return err
	}
}

func normalizeImageBuilder(builder string) (string, error) {
	name, err := buildpreflight.NormalizeBuilder(builder)
	return name, builderError(builder, err)
}

func shouldUseBuildkitOnDevice() bool {
	return buildpreflight.ShouldUseBuildkit(imagebuild.ImageBuilderLookPath)
}

func hasContainerBuildFile(dir string) bool {
	return projectinput.HasContainerBuildFile(dir)
}

// agentConn is nil-safe access to a selected device's agent connection, so
// callers that may not have resolved a device can still ask for one.
func agentConn(target *SelectedDevice) *grpcclient.AgentConnection {
	if target == nil {
		return nil
	}
	return target.Agent
}

type BuildOption = projectinput.BuildOption

// injectDebugpy builds a wrapper image on top of the given image that installs debugpy.
func injectDebugpy(ctx context.Context, registryAddr, registryImage, platform string, buildArgs map[string]string, streamOutput io.Writer, useMTLS bool) error {
	tmpDir, err := os.MkdirTemp("", "wendy-debugpy-*")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	dockerfile := fmt.Sprintf("FROM %s\nUSER root\nRUN pip install debugpy\n", registryImage)
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return fmt.Errorf("writing debugpy Dockerfile: %w", err)
	}

	return cliBuilder.BuildAndPushImage(ctx, tmpDir, registryAddr, registryImage, platform, "", buildArgs, "", streamOutput, streamOutput, useMTLS, nil)
}

type dockerRuntime = buildpreflight.Runtime
type dockerHostOS = string

const (
	dockerHostOSDarwin  = "darwin"
	dockerHostOSWindows = "windows"
)

var darwinDockerRuntimes = buildpreflight.Runtimes(dockerHostOSDarwin)
var windowsDockerRuntimes = buildpreflight.Runtimes(dockerHostOSWindows)

var (
	dockerLookPathFn    = exec.LookPath
	dockerStatFn        = os.Stat
	dockerVersionOKFn   = buildpreflight.DefaultDocker().VersionOK
	dockerOpenRuntimeFn = func(ctx context.Context, appPath string) error {
		return exec.CommandContext(ctx, "open", "-a", appPath).Run()
	}
	dockerInstallRuntimeFn = func(ctx context.Context) error {
		installCmd := exec.CommandContext(ctx, "brew", "install", "--cask", "docker")
		installCmd.Stdout = os.Stdout
		installCmd.Stderr = os.Stderr
		return installCmd.Run()
	}
	dockerConfirmFn = func(ctx context.Context, question string) (bool, error) {
		return tui.ConfirmDefaultYes(question, tea.WithContext(ctx), tea.WithOutput(os.Stderr))
	}
)

func confirmDockerRuntime(ctx context.Context, question string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	accepted, err := dockerConfirmFn(ctx, question)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return mapConfirmCancel(accepted, err)
}

// dockerVersionProbeTimeout bounds each `docker version` probe that
// ensureDockerDaemon runs on the `wendy run` / `wendy build` path. The probe
// round-trips to the daemon, and a wedged one — the socket accepts the
// connection but nothing answers (Docker Desktop mid-update, its VM stuck
// after sleep) — used to stall a deploy indefinitely. A healthy daemon answers
// in well under a second, and even a busy one (a large build in flight, the VM
// just resumed) within a few, so 10 s leaves ample headroom before calling it
// unresponsive. A var so tests can shrink it.
var dockerVersionProbeTimeout = buildpreflight.DefaultDocker().ProbeTimeout

// dockerDaemonPollInterval is how often ensureDockerDaemon re-probes a daemon
// it is waiting for, and dockerDaemonReadyWait how long it waits at most.
// Vars so tests can shrink them.
var (
	dockerDaemonPollInterval = buildpreflight.DefaultDocker().PollInterval
	dockerDaemonReadyWait    = buildpreflight.DefaultDocker().ReadyWait
)

func dockerPreflight(hostOS dockerHostOS) buildpreflight.Docker {
	d := buildpreflight.DefaultDocker()
	d.HostOS = hostOS
	switch hostOS {
	case dockerHostOSDarwin:
		d.Runtimes = darwinDockerRuntimes
	case dockerHostOSWindows:
		d.Runtimes = windowsDockerRuntimes
	default:
		d.Runtimes = nil
	}
	d.LookPath, d.Stat, d.VersionOK = dockerLookPathFn, dockerStatFn, dockerVersionOKFn
	d.ProbeTimeout, d.PollInterval, d.ReadyWait = dockerVersionProbeTimeout, dockerDaemonPollInterval, dockerDaemonReadyWait
	d.Log = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format, args...) }
	if isInteractiveTerminalFn() {
		d.Install = offerDockerInstall
	}
	// A person may have piped output, preventing a prompt but still allowing
	// runtime startup. Headless runs never open an application.
	if humanPresent() {
		d.Open = offerDockerOpen
	}
	return d
}

func offerDockerInstall(ctx context.Context) (bool, error) {
	accepted, err := confirmDockerRuntime(ctx, "Docker runtime app and docker CLI were not found. Install Docker Desktop now with 'brew install --cask docker'?")
	if err != nil || !accepted {
		return false, err
	}
	fmt.Fprintln(os.Stderr, "[docker] Installing Docker Desktop via Homebrew...")
	if err := dockerInstallRuntimeFn(ctx); err != nil {
		return false, commandErrorf(errBuilderUnavailable, "failed to install Docker Desktop: %w", err)
	}
	return true, nil
}

func offerDockerOpen(ctx context.Context, rt dockerRuntime) (bool, error) {
	if isInteractiveTerminalFn() {
		accepted, err := confirmDockerRuntime(ctx, fmt.Sprintf("Docker daemon is not running or is still starting for %s. Open it now?", rt.Name))
		if err != nil || !accepted {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fmt.Fprintf(os.Stderr, "[docker] Opening %s...\n", rt.Name)
	if err := dockerOpenRuntimeFn(ctx, rt.App); err != nil {
		return false, commandErrorf(errBuilderUnavailable, "docker daemon is not running: could not open %s: %w", rt.Name, err)
	}
	return true, nil
}

func dockerDaemonReady(ctx context.Context) (bool, error) {
	ready, err := dockerPreflight(runtime.GOOS).Ready(ctx)
	return ready, builderError("", err)
}

func ensureDockerDaemon(ctx context.Context) error {
	return ensureDockerDaemonForHostOS(ctx, runtime.GOOS)
}
func ensureDockerDaemonForHostOS(ctx context.Context, hostOS dockerHostOS) error {
	return builderError("", dockerPreflight(hostOS).Ensure(ctx))
}

func contextWithQuietBuildLog(ctx context.Context, quiet bool) context.Context {
	return context.WithValue(ctx, imagebuild.QuietBuildLogKey{}, quiet)
}

// noteComposeChunkStall remembers a stalled uncompressed compose push, so the
// device's next deploy uses gzip, and says so in the service's log. Compose
// has no reconnect-and-retry loop; its existing registry fallback finishes
// this deploy.
func noteComposeChunkStall(logOutput io.Writer, chunkErr error, cfg chunkUploadConfig) {
	if !errors.Is(chunkErr, chunkupload.ErrStalled) {
		return
	}
	_ = rememberChunkUploadStall(cfg.stallKey, time.Now())
	fmt.Fprintf(logOutput, "[chunks] no upload progress for %s; this device uses gzip for the next %d days\n", cfg.stallTimeout, chunkStallMemoryDays)
}

// buildAndPrepareComposeImageForAgent is the default Compose image path. It
// builds into the same persistent OCI layout used by single-service chunk
// deploys, updates Stagefile app layers natively when dependencies are stable,
// and transfers missing content-defined chunks straight to the agent. The
// prepared image is registered under repo:latest, so Compose's existing
// CreateContainer orchestration can consume it without a registry round-trip.
//
// In auto mode, missing chunk RPCs fall back to pushing this exact already-
// built layout through the existing registry route. Cloud v2 stops on other
// chunk failures; LAN and legacy Cloud keep their broader fallback behavior.
func buildAndPrepareComposeImageForAgent(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer) error {
	return buildAndPrepareComposeImage(ctx, conn, regPort, agentOS, builder, dir, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput, true)
}

func buildAndPrepareComposeImageForAgentForce(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer) error {
	return buildAndPrepareComposeImage(ctx, conn, regPort, agentOS, builder, dir, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput, false)
}

func buildAndPrepareComposeImage(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer, allowRegistryFallback bool) error {
	normalized, err := resolveOCIExportBuilder(builder)
	if err != nil {
		return err
	}
	if normalized != imagebuild.ImageBuilderDocker && normalized != imagebuild.ImageBuilderBuildkit {
		return cliBuilder.BuildAndPushImageForAgent(ctx, conn, regPort, agentOS, builder, dir, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput)
	}

	userCache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("finding user cache directory: %w", err)
	}
	repo = strings.ToLower(repo)
	layoutDir := imagebuild.ChunkLayoutDir(userCache, repo, platform)
	releaseLayout, err := imagebuild.LockOCILayoutDirNotify(ctx, layoutDir, cliBuilder.OCILayoutBuildWaitNotice(ctx, repo, logOutput))
	if err != nil {
		return err
	}
	defer releaseLayout()
	defer func() { _ = imagebuild.GcOCILayoutDir(layoutDir) }()

	native, err := cliBuilder.BuildOrUpdateOCILayout(dir, dockerfile, platform, imagebuild.ResolvedStagefileBackend(ctx), buildArgs, layoutDir, func() error {
		return cliBuilder.BuildImageToOCILayoutDir(ctx, dir, dockerfile, platform, buildArgs, normalized, layoutDir, streamOutput, logOutput)
	})
	if err != nil {
		return err
	}
	if native {
		fmt.Fprintln(logOutput, "[stagefile] app layer(s) resolved natively; buildx and cache export skipped")
	}

	layers, imageConfig, err := imagebuild.ReadOCILayoutDirLayers(layoutDir, platform)
	if err != nil {
		return err
	}
	if reporter, ok := streamOutput.(interface{ ReportImageContent([]string) }); ok {
		diffIDs := make([]string, 0, len(layers))
		for _, layer := range layers {
			if layer.DiffID == "" {
				diffIDs = nil
				break
			}
			diffIDs = append(diffIDs, layer.DiffID)
		}
		if len(diffIDs) > 0 {
			reporter.ReportImageContent(diffIDs)
		}
	}
	imageSignature, err := readOptionalSignature(os.Getenv(imageSignaturePathEnv))
	if err != nil {
		return fmt.Errorf("reading image signature from %s: %w", imageSignaturePathEnv, err)
	}
	if reporter, ok := streamOutput.(interface{ ReportImagePreparationQueued() }); ok {
		reporter.ReportImagePreparationQueued()
	}
	releasePrepare, err := acquireComposePrepare(ctx)
	if err != nil {
		return err
	}
	defer releasePrepare()
	// Match the reference Compose passes to CreateContainer below. PrepareImage
	// records this exact name in containerd even though no registry is involved.
	imageName := fmt.Sprintf("localhost:%d/%s:latest", regPort, repo)
	prepare := func(prepareCtx context.Context, headers []*agentpb.RunContainerLayerHeader) error {
		_, prepareErr := conn.ContainerService.PrepareImage(prepareCtx, &agentpb.RunContainerLayersRequest{
			ImageName:      imageName,
			Layers:         headers,
			ImageConfig:    imageConfig,
			ImageSignature: imageSignature,
		})
		if prepareErr != nil && conn.IsCloudV2 {
			return &cloudImagePrepareError{prepareErr}
		}
		return prepareErr
	}
	uploadCfg := chunkUploadConfigFor(ctx, conn)
	var progress *chunkPushProgress
	if conn.IsCloudV2 {
		progress = newChunkPushProgress()
	}
	if _, chunkErr := pushLayersByChunksWithPrepareMode(ctx, conn.ContainerService, layers, prepare, streamOutput, true, progress, uploadCfg); chunkErr == nil {
		fmt.Fprintf(logOutput, "[chunks] prepared %s from missing content\n", imageName)
		return nil
	} else if ctx.Err() != nil {
		return chunkErr
	} else if conn.IsCloudV2 && (!allowRegistryFallback || !isUnimplementedRPCError(chunkErr)) {
		fmt.Fprintf(logOutput, "[chunks] image preparation failed: %v\n", chunkErr)
		if retryableTunnelError(chunkErr) {
			return cloudChunkTransferError(conn.Host, progress.Snapshot(), chunkErr, nil)
		}
		return cloudChunkDeployFailure(chunkErr)
	} else if blocksChunkPrepareFallback(chunkErr) || chunkFailureRepeatsOnRegistryPush(chunkErr, builder) {
		return chunkErr
	} else if !allowRegistryFallback {
		noteComposeChunkStall(logOutput, chunkErr, uploadCfg)
		return fmt.Errorf("chunk-diff image preparation failed and --chunking=force disables the registry fallback: %w", chunkErr)
	} else {
		noteComposeChunkStall(logOutput, chunkErr, uploadCfg)
		fmt.Fprintf(logOutput, "[chunks] prepare unavailable (%v); falling back to registry push of the existing OCI layout\n", chunkErr)
		if reporter, ok := streamOutput.(interface{ ReportRegistryFallback(error) }); ok {
			reporter.ReportRegistryFallback(chunkErr)
		}
	}

	registryAddr, useMTLS, cleanup, dialErr, resolveErr := cliBuilder.ResolveRegistryForSwiftAgent(ctx, conn, regPort)
	if resolveErr != nil {
		return resolveErr
	}
	defer cleanup()
	if err := cliBuilder.PushOCILayoutToRegistry(ctx, layoutDir, platform, registryAddr, repo, useMTLS); err != nil {
		return imagebuild.MaybeRegistryUnavailable(agentOS, conn.Host, dialErr, err)
	}
	return nil
}

// appleContainerStartTimeout bounds how long we wait for the Apple Container
// system to become ready after `container system start`.
// appleContainerStatusPollInterval is how often readiness is re-checked.
// Both are vars so tests can shrink them.
var (
	appleContainerStartTimeout       = buildpreflight.DefaultApple().StartTimeout
	appleContainerStatusPollInterval = buildpreflight.DefaultApple().PollInterval
)

func applePreflight(assumeYes bool) buildpreflight.Apple {
	a := buildpreflight.DefaultApple()
	a.GOOS, a.GOARCH = imagebuild.ImageBuilderHostGOOS(), imagebuild.ImageBuilderHostGOARCH()
	a.CommandContext, a.LookPath = imagebuild.ImageBuilderCommandContext, imagebuild.ImageBuilderLookPath
	a.StartTimeout, a.PollInterval = appleContainerStartTimeout, appleContainerStatusPollInterval
	if !assumeYes && isInteractiveTerminalFn() {
		a.Confirm = func() bool { return confirmFn("Apple Container system is not running. Start it now?") }
	}
	a.Starting = func() { fmt.Fprintln(os.Stderr, "[apple-container] Starting Apple Container system...") }
	a.Started = func() { fmt.Fprintln(os.Stderr, "[apple-container] Apple Container system is ready") }
	return a
}

func checkAppleContainerBuilder(ctx context.Context) error {
	return builderError("", applePreflight(true).Check(ctx))
}

func ensureAppleContainerSystem(ctx context.Context, assumeYes bool) error {
	return builderError("", applePreflight(assumeYes).Ensure(ctx))
}

func ensureAppleContainerSystemForBuilder(ctx context.Context, builder string, assumeYes bool) error {
	return builderError(builder, applePreflight(assumeYes).ForBuilder(ctx, builder))
}

// registryHost formats a host:port for use in a registry image reference,
// wrapping IPv6 addresses in brackets as required by RFC 3986.
// If the host is a hostname (not an IP), it is resolved to an IP address first
// so that Docker buildx (which runs inside a VM with its own DNS) can reach the
// device registry even when the hostname is only resolvable via mDNS or
// Tailscale DNS on the host machine.
//
// IPv6 link-local addresses (fe80::/10) contain a zone ID (e.g. %en0) that is
// meaningful only on the host machine and cannot be used inside a Docker
// buildkit container. For literal IP inputs the zone ID is stripped; for
// hostnames the resolver prefers routable IPv4 or global IPv6 addresses.
func registryHost(host string, port int) string {
	host = cliBuilder.ResolveRegistryIP(host)
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// startMTLSRegistryProxy starts a local plain-TCP listener that tunnels each
// accepted connection to target over mTLS using the CLI's client certificate.
// This lets tools that cannot perform mTLS (e.g. swift-container-plugin) push
// to provisioned devices through a localhost address with plain HTTP.
func startMTLSRegistryProxy(ctx context.Context, target string) (*imagebuild.RegistryProxy, error) {
	certInfo := loadCLICert()
	if certInfo == nil {
		return nil, fmt.Errorf("no CLI certificates available")
	}
	keyPEM, err := certInfo.PrivateKeyPEM()
	if err != nil {
		return nil, fmt.Errorf("loading client key: %w", err)
	}
	tlsCert, err := certs.TLSKeyPair(certInfo.PemCertificate, certInfo.PemCertificateChain, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("loading client certificate: %w", err)
	}
	caPool := x509.NewCertPool()
	if certs.AppendChainToPool(caPool, certInfo.PemCertificateChain) == 0 {
		return nil, fmt.Errorf("no valid CA certificates found in certInfo.PemCertificateChain")
	}
	tlsCfg := &tls.Config{
		// Skip hostname verification; full chain validation happens in VerifyConnection.
		InsecureSkipVerify: true, //nolint:gosec
		MinVersion:         tls.VersionTLS12,
		Certificates:       []tls.Certificate{tlsCert},
		VerifyConnection:   imagebuild.WendyRegistryServerVerifier(caPool),
	}
	dialer := &tls.Dialer{Config: tlsCfg}
	return imagebuild.StartRegistryProxyWithDialer(ctx, "127.0.0.1:0", func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp", target)
	}, target)
}

// swiftBuildConfig maps the --debug flag onto a SwiftPM build configuration.
func swiftBuildConfig(debug bool) string {
	if debug {
		return "debug"
	}
	return "release"
}

// buildSwiftDockerImage cross-compiles a Swift package for Linux and builds a
// Docker image containing the resulting binary. Returns the Docker image name.
// Used for Swift projects that do not have a Dockerfile (Docker provider,
// local build path, and provider-build path). buildConfig is the SwiftPM
// configuration to compile with — use swiftBuildConfig to derive it from --debug.
func buildSwiftDockerImage(ctx context.Context, dir, product, arch, buildConfig string, toolchainStdout, toolchainStderr io.Writer) (string, error) {
	// Create a temp directory with the binary and a minimal Dockerfile.
	tmpDir, err := os.MkdirTemp("", "wendy-swift-docker-*")
	if err != nil {
		return "", fmt.Errorf("creating temp directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if err := prepareSwiftImageContext(ctx, dir, tmpDir, product, arch, buildConfig, "", toolchainStdout, toolchainStderr); err != nil {
		return "", err
	}
	// Build the Docker image with a sanitised name.
	imageName := sanitizeDockerImageName(product) + ":latest"
	dockerCmd := exec.CommandContext(ctx, "docker", "build", "-t", imageName, ".")
	dockerCmd.Dir = tmpDir
	dockerCmd.Stdout = os.Stdout
	dockerCmd.Stderr = os.Stderr
	if err := dockerCmd.Run(); err != nil {
		return "", commandErrorf(errBuildFailed, "docker build: %w", err)
	}

	return imageName, nil
}

// prepareSwiftImageContext cross-compiles the product and stages a runtime image.
func prepareSwiftImageContext(ctx context.Context, dir, imageDir, product, arch, buildConfig, scratch string, stdout, stderr io.Writer) error {
	sdk, err := swifttoolchain.FindSwiftSDK(ctx, arch, stdout, stderr)
	if err != nil {
		return fmt.Errorf("finding Swift SDK: %w", err)
	}

	cliLogln("Cross-compiling %s for linux/%s (%s)...", product, arch, buildConfig)
	args := []string{"build", "-c", buildConfig, "--swift-sdk=" + sdk}
	if scratch != "" {
		args = append(args, "--scratch-path", scratch)
	}
	buildCmd := swifttoolchain.SwiftCommandContext(ctx, append(args, "--product", product)...)
	buildCmd.Dir = dir
	buildCmd.Stdout = stdout
	buildCmd.Stderr = stderr
	if err := buildCmd.Run(); err != nil {
		return commandErrorf(errBuildFailed, "swift build: %w", err)
	}

	// Determine the binary output path.
	showBinCmd := swifttoolchain.SwiftCommandContext(ctx, append(args, "--show-bin-path")...)
	showBinCmd.Dir = dir
	showBinCmd.Stderr = stderr
	out, err := showBinCmd.Output()
	if err != nil {
		return fmt.Errorf("swift build --show-bin-path: %w", err)
	}
	binDir := strings.TrimSpace(string(out))
	srcBin := filepath.Join(binDir, product)

	// Copy the cross-compiled binary to a fixed name to avoid Dockerfile
	// issues with special characters in Swift product names.
	payload := filepath.Join(imageDir, "payload")
	if err := os.MkdirAll(payload, 0o755); err != nil {
		return err
	}
	dstBin := filepath.Join(payload, "app")
	if err := copyBinary(srcBin, dstBin); err != nil {
		return fmt.Errorf("copying binary: %w", err)
	}

	// A private scratch build contains only outputs for the selected product.
	// SwiftPM looks for resource bundles and linked Swift libraries beside it.
	if scratch != "" {
		entries, err := os.ReadDir(binDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasSuffix(name, ".resources") || strings.HasSuffix(name, ".so") {
				if err := os.Rename(filepath.Join(binDir, name), filepath.Join(payload, name)); err != nil {
					return fmt.Errorf("staging Swift runtime file %s: %w", name, err)
				}
			}
		}
	}

	// Write a minimal Dockerfile using the fixed binary name.
	dockerfile := fmt.Sprintf("FROM swift:%s-slim\nCOPY payload/ /usr/local/bin/\nCMD [\"app\"]\n",
		swifttoolchain.DefaultVersion)
	if err := os.WriteFile(filepath.Join(imageDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return fmt.Errorf("writing Dockerfile: %w", err)
	}

	return nil
}

// sanitizeDockerImageName produces a valid Docker image reference component
// from an arbitrary string (e.g. a Swift product name).
func sanitizeDockerImageName(name string) string {
	name = strings.ToLower(name)
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	result := strings.Trim(b.String(), "-.")
	if result == "" {
		return "wendy-app"
	}
	return result
}

// copyBinary copies a file from src to dst with mode 0755.
func copyBinary(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	mode := srcInfo.Mode().Perm() | 0o111

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
