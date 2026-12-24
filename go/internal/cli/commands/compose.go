package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/distribution/reference"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"
)

func normalizeImageRef(ref string) string { return projectservices.NormalizeImageRef(ref) }

func imageRefContentPinned(ref string) bool {
	parsed, err := reference.ParseAnyReference(strings.TrimSpace(ref))
	if err != nil {
		return false
	}
	_, ok := parsed.(reference.Digested)
	return ok
}

func composeServiceWatchHash(imageIdentity string, cfg *appconfig.AppConfig, cmd string, userArgs []string, restartPolicy *agentpb.RestartPolicy, env []string) (string, error) {
	return watchDesiredHash(struct {
		ImageIdentity string
		Config        *appconfig.AppConfig
		Cmd           string
		UserArgs      []string
		RestartPolicy *agentpb.RestartPolicy
		Env           []string
	}{imageIdentity, cfg, cmd, userArgs, restartPolicy, env})
}

// planComposeBuildSkips returns built-image services whose complete desired
// state matches the last successful device preparation, whose container is
// still known to the device, and whose exact uncompressed image layers remain
// in its content store. Every check fails closed: a stale local fingerprint or
// a device-side GC can only cause an unnecessary preparation, never stale code.
func planComposeBuildSkips(ctx context.Context, conn *grpcclient.AgentConnection, deviceKey string, desiredHashes map[string]string, svcCfgs map[string]*appconfig.AppConfig, states map[string]agentpb.AppRunningState) map[string]bool {
	skip := map[string]bool{}
	if os.Getenv("WENDY_PUSH_SKIP") == "0" {
		return skip
	}
	for name, desiredHash := range desiredHashes {
		cfg := svcCfgs[name]
		if cfg == nil || desiredHash == "" {
			continue
		}
		if _, present := states[strings.ToLower(cfg.ContainerName())]; !present {
			continue
		}
		fp, ok := imagebuild.LoadDeployFingerprint(serviceFingerprintKey(cfg.AppID, name), deviceKey)
		if !ok || fp.InputHash != desiredHash || !deviceHasAllLayers(ctx, conn, fp.LayerDiffIDs) {
			continue
		}
		skip[name] = true
	}
	return skip
}

type composeConfig = projectinput.ComposeConfig

type composeService = projectinput.ComposeService

// composeBuildJob is all per-service state needed after Compose parsing and
// Stagefile compilation have completed. Keeping preparation out of the build
// goroutines avoids duplicate writes when several services intentionally share
// one context and build file.
type composeBuildJob struct {
	contextDir string
	dockerfile string
	repo       string
	buildArgs  map[string]string
}

// imageBuildProgressWriter adapts the common chunk/preparation progress
// callbacks and captures the prepared image identity for both Compose and
// wendy.json multi-service schedulers.
type imageBuildProgressWriter struct {
	io.Writer
	emit          func(tui.BuildStepEvent)
	reportContent func([]string)
	progressMu    sync.Mutex
	uploadStarted bool
}

func (w *imageBuildProgressWriter) emitEvent(e tui.BuildStepEvent) {
	if w.emit != nil {
		w.emit(e)
	}
}

// ReportImageContent records the uncompressed identities of the image that was
// prepared on the device. Keeping this on the same writer used for chunk
// progress lets both service schedulers persist a fail-closed deploy fingerprint
// without coupling their generic build function signatures to OCI internals.
func (w *imageBuildProgressWriter) ReportImageContent(diffIDs []string) {
	if w.reportContent != nil {
		w.reportContent(append([]string(nil), diffIDs...))
	}
}

func (w *imageBuildProgressWriter) ReportChunkTransfer(current, total int64, rate float64) {
	w.progressMu.Lock()
	defer w.progressMu.Unlock()
	w.uploadStarted = true
	w.emitEvent(tui.BuildStepEvent{
		ID:      "chunk-upload",
		Kind:    tui.BuildVertexExport,
		Display: "uploading missing chunks",
		Status:  tui.BuildStepRunning,
		Bytes:   tui.ByteProgress{Current: current, Total: total, Rate: rate},
	})
}

func (w *imageBuildProgressWriter) ReportChunkIndex(current, total int64, rate float64, done bool) {
	status := tui.BuildStepRunning
	if done {
		status = tui.BuildStepDone
	}
	w.progressMu.Lock()
	defer w.progressMu.Unlock()
	// Indexing and upload intentionally overlap across layers. The Compose TUI
	// has one detail line per service, so once upload begins it is the more useful
	// signal and late index updates must not repeatedly replace it. Still forward
	// the terminal event so consumers can close the synthetic index step.
	if w.uploadStarted && status == tui.BuildStepRunning {
		return
	}
	w.emitEvent(tui.BuildStepEvent{
		ID:      "chunk-index",
		Kind:    tui.BuildVertexSetup,
		Display: "indexing changed layer content",
		Status:  status,
		Bytes:   tui.ByteProgress{Current: current, Total: total, Rate: rate},
	})
}

func (w *imageBuildProgressWriter) ReportRegistryFallback(reason error) {
	detail := "chunk preparation unavailable"
	if reason != nil {
		detail = fmt.Sprintf("chunk preparation unavailable: %v", reason)
	}
	w.emitEvent(tui.BuildStepEvent{
		ID:      "registry-fallback",
		Kind:    tui.BuildVertexExport,
		Display: "uploading image via registry fallback",
		Status:  tui.BuildStepRunning,
		Detail:  detail,
	})
}

func (w *imageBuildProgressWriter) ReportImagePreparation() {
	w.emitEvent(tui.BuildStepEvent{
		ID:      "image-prepare",
		Kind:    tui.BuildVertexExport,
		Display: "preparing image on device",
		Status:  tui.BuildStepRunning,
	})
}

func (w *imageBuildProgressWriter) ReportImagePreparationQueued() {
	w.emitEvent(tui.BuildStepEvent{
		ID:      "image-prepare-queue",
		Kind:    tui.BuildVertexExport,
		Display: "waiting for device preparation slot",
		Status:  tui.BuildStepRunning,
	})
}

// buildComposeServiceImage is replaceable in tests so the parallel scheduler
// can be exercised without Docker or a device registry.
var buildComposeServiceImage = buildAndPrepareComposeImageForAgent

const maxConcurrentComposePrepares = 2

type composePrepareLimiterKey struct{}

func withComposePrepareLimiter(ctx context.Context) context.Context {
	return context.WithValue(ctx, composePrepareLimiterKey{}, make(chan struct{}, maxConcurrentComposePrepares))
}

func acquireComposePrepare(ctx context.Context) (func(), error) {
	limiter, _ := ctx.Value(composePrepareLimiterKey{}).(chan struct{})
	if limiter == nil {
		return func() {}, nil
	}
	select {
	case limiter <- struct{}{}:
		return func() { <-limiter }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// buildComposeServicesParallel runs independent Compose image jobs
// concurrently. By default each job builds a persistent OCI layout and sends
// only content chunks the device does not already have; --chunking=off keeps
// the registry-push path for compatibility.
func buildComposeServicesParallel(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, platform, chunking string, jobs map[string]composeBuildJob, maxConcurrency int, quietBuild bool) (map[string]error, map[string][]string, error) {
	buildCtx, cancelBuild := context.WithCancel(ctx)
	defer cancelBuild()
	buildCtx = withComposePrepareLimiter(buildCtx)
	// Tag the context so ociLayoutBuildWaitNotice knows quietBuild routes every
	// worker's logOutput into a failure-only buffer below, regardless of
	// terminal interactivity (see quietBuildLogKey).
	buildCtx = contextWithQuietBuildLog(buildCtx, quietBuild)

	names := make([]string, 0, len(jobs))
	for name := range jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return map[string]error{}, map[string][]string{}, nil
	}

	concurrency := resolveBuildConcurrency(len(names), maxConcurrency)
	if !quietBuild && maxConcurrency > 0 && concurrency < len(names) {
		cliLogln("Building up to %d service(s) at a time (--max-concurrency).", concurrency)
	}

	type result struct {
		name         string
		err          error
		log          string
		layerDiffIDs []string
	}
	results := make(chan result, len(names))
	sem := make(chan struct{}, concurrency)

	var prog *tea.Program
	if !quietBuild && isInteractiveTerminal() && !detachedJSONRun(ctx) {
		prog = tui.NewProgressProgram(tui.NewMultiSpinner(fmt.Sprintf("Building %d Compose service(s)...", len(names)), names))
	}

	var wg sync.WaitGroup
	for _, name := range names {
		job := jobs[name]
		wg.Add(1)
		go func(name string, job composeBuildJob) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-buildCtx.Done():
				results <- result{name: name, err: buildCtx.Err()}
				return
			}
			defer func() { <-sem }()
			if err := buildCtx.Err(); err != nil {
				results <- result{name: name, err: err}
				return
			}

			if prog != nil {
				prog.Send(tui.MultiSpinnerStartMsg{Name: name})
			} else if !quietBuild {
				cliLogln("Building service %s for %s...", name, tui.Value(platform))
			}

			start := time.Now()
			var logBuf bytes.Buffer
			var buildOut io.Writer = runProgressWriter(ctx)
			var logOut io.Writer = os.Stderr
			var layerDiffIDs []string
			var tally func() tui.BuildTally = func() tui.BuildTally { return tui.BuildTally{} }
			var emit func(tui.BuildStepEvent)
			if prog != nil {
				var getTally func() tui.BuildTally
				emit, getTally = newServiceProgressEmitter(prog, name)
				tally = getTally
				buildOut = io.MultiWriter(tui.NewBuildParser(emit), &logBuf)
				logOut = &logBuf
			} else if quietBuild {
				buildOut = &logBuf
				logOut = &logBuf
			}
			buildOut = &imageBuildProgressWriter{
				Writer: buildOut,
				emit:   emit,
				reportContent: func(ids []string) {
					layerDiffIDs = ids
				},
			}

			// The repo also scopes buildx's local cache export. Concurrent writers
			// must not share that directory; BuildKit cache mounts inside the
			// builder (APT, pip, etc.) remain shared by their explicit mount IDs.
			buildImage := buildComposeServiceImage
			if chunking == chunkingOff {
				buildImage = cliBuilder.BuildAndPushImageForAgent
			} else if chunking == chunkingForce {
				buildImage = buildAndPrepareComposeImageForAgentForce
			}
			err := buildImage(buildCtx, conn, regPort, agentOS, builder, job.contextDir, job.repo, platform, job.dockerfile, job.buildArgs, job.repo, buildOut, logOut)
			dur := time.Since(start)
			if prog != nil {
				t := tally()
				prog.Send(tui.MultiSpinnerDoneMsg{Name: name, Err: err, Dur: dur, Cached: t.Cached, Rebuilt: t.Rebuilt})
			} else if err != nil {
				if buildCtx.Err() == nil {
					if !quietBuild {
						cliLogln("Service %s build failed: %v", name, err)
					}
				}
			} else if !quietBuild {
				cliLogln("Service %s built (%s).", name, dur.Round(time.Millisecond))
			}
			results <- result{name: name, err: err, log: logBuf.String(), layerDiffIDs: layerDiffIDs}
		}(name, job)
	}

	go func() {
		wg.Wait()
		close(results)
		if prog != nil {
			prog.Send(tui.MultiSpinnerAllDoneMsg{})
		}
	}()

	var progressErr error
	if prog != nil {
		final, runErr := runBuildProgressProgram(prog)
		if runErr != nil {
			cancelBuild()
			progressErr = fmt.Errorf("compose build progress TUI: %w", runErr)
		} else if fm, ok := final.(tui.MultiSpinnerModel); !ok {
			cancelBuild()
			progressErr = fmt.Errorf("compose build progress TUI: unexpected final model %T", final)
		} else if errors.Is(fm.Err(), tui.ErrCancelled) {
			cancelBuild()
			progressErr = ErrUserCancelled
		}
	}

	failed := map[string]error{}
	content := map[string][]string{}
	for r := range results {
		if r.err == nil {
			if len(r.layerDiffIDs) > 0 {
				content[r.name] = r.layerDiffIDs
			}
			continue
		}
		failed[r.name] = r.err
		if progressErr == nil && buildCtx.Err() == nil && r.log != "" && !imagebuild.IsRegistryUnavailable(r.err) {
			fmt.Fprintf(os.Stderr, "\n[%s] build log:\n%s", r.name, r.log)
		}
	}
	if progressErr != nil {
		return nil, nil, progressErr
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return failed, content, nil
}

func composeBuildContext(svc composeService, projectDir string) (string, string, map[string]string, error) {
	dir, file, args, err := projectinput.ComposeBuildContext(svc, projectDir)
	return dir, file, args, projectInputError(err)
}

// composeGPUArch is the GPU architecture every buildable service in a compose
// project compiles against. The device is asked once for the whole project,
// and only if some service actually declares a cuda: stage.
func composeGPUArch(ctx context.Context, projectDir string, cfg *composeConfig, conn *grpcclient.AgentConnection) string {
	var dirs []string
	for _, svc := range cfg.Services {
		ctxDir, _, _, err := composeBuildContext(svc, projectDir)
		if err != nil || ctxDir == "" {
			continue
		}
		dirs = append(dirs, ctxDir)
	}
	return imagebuild.ResolveGPUArchForDirs(ctx, dirs, "", conn)
}

// composeStagefileOverride compiles every compose service whose build context
// carries a Stagefile and writes a docker-compose override file pointing those
// services at their compiled Dockerfile.generated — `docker compose build`
// itself knows nothing about build.stagefile.yaml. Returns "" when no service
// uses a Stagefile. The caller must invoke cleanup (when non-nil) after the
// compose build finishes.
func composeStagefileOverride(dir, gpuArch string, sfOpts ...stagefile.Option) (path string, cleanup func(), err error) {
	cfg, _, err := projectinput.ParseComposeFile(dir)
	if err != nil {
		return "", nil, err
	}
	companion, _, err := appconfig.LoadComposeCompanion(dir)
	if err != nil {
		return "", nil, fmt.Errorf("companion wendy.json: %w", err)
	}
	serviceConfigs, _, err := projectinput.BuildComposeServiceConfigs(strings.ToLower(filepath.Base(dir)), cfg, companion)
	if err != nil {
		return "", nil, err
	}
	builder := cliBuilder.ForBuild(imagebuild.WithStagefileBuild(context.Background()))
	overrides := map[string]any{}
	for name, svc := range cfg.Services {
		ctxDir, dockerfile, _, err := composeBuildContext(svc, dir)
		if err != nil {
			return "", nil, fmt.Errorf("service %s: %w", name, err)
		}
		if ctxDir == "" || !stagefile.IsSourceName(dockerfile) {
			continue
		}
		serviceOpts := append([]stagefile.Option{}, sfOpts...)
		serviceOpts = append(serviceOpts, imagebuild.FrameworkStagefileOptions(serviceConfigs[name].Frameworks)...)
		compiled, err := builder.PrepareDockerBuildFile(ctxDir, dockerfile, gpuArch, serviceOpts...)
		if err != nil {
			return "", nil, fmt.Errorf("service %s: %w", name, err)
		}
		ctxRel, err := filepath.Rel(dir, ctxDir)
		if err != nil {
			ctxRel = ctxDir
		}
		overrides[name] = map[string]any{
			"build": map[string]string{"context": ctxRel, "dockerfile": compiled},
		}
	}
	if len(overrides) == 0 {
		return "", nil, nil
	}
	data, err := yaml.Marshal(map[string]any{"services": overrides})
	if err != nil {
		return "", nil, fmt.Errorf("marshaling compose override: %w", err)
	}
	f, err := os.CreateTemp("", "wendy-compose-stagefile-*.yml")
	if err != nil {
		return "", nil, fmt.Errorf("creating compose override: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, fmt.Errorf("writing compose override: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, fmt.Errorf("closing compose override: %w", err)
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

func composeArgv(svc composeService) (string, []string) { return projectservices.ComposeArgv(svc) }

func shellSplit(s string) []string { return projectservices.ShellSplit(s) }

func composeEnv(svc composeService) []string { return projectservices.ComposeEnv(svc) }

func composeRestartPolicy(restart string) *agentpb.RestartPolicy {
	return projectservices.ComposeRestartPolicy(restart)
}

func composeWatchAppID(projectName string, companion *appconfig.AppConfig, svcCfgs map[string]*appconfig.AppConfig) string {
	return projectservices.ComposeAppID(projectName, companion, svcCfgs)
}

func composeAppLevelAgentHookDropped(appLevelCfg *appconfig.AppConfig) bool {
	return projectservices.ComposeAppLevelAgentHookDropped(appLevelCfg)
}

func composeServiceLifecycleConfigs(svcCfgs map[string]*appconfig.AppConfig, companion *appconfig.AppConfig) map[string]*appconfig.AppConfig {
	return projectservices.ComposeServiceLifecycleConfigs(svcCfgs, companion)
}

// serviceLogPalette is the fixed color rotation for service name prefixes.
var serviceLogPalette = []lipgloss.Color{
	tui.Sky500,                // cyan-ish
	tui.Amber500,              // yellow
	tui.Emerald400,            // green
	lipgloss.Color("#c084fc"), // magenta
	lipgloss.Color("#60a5fa"), // blue
	tui.Red500,                // red
}

// serviceLogWriter buffers output for a single service and writes complete
// lines prefixed with a color-coded, column-aligned service name.
// It is safe to call Write from a single goroutine; Flush drains any partial line.
type serviceLogWriter struct {
	mu     *sync.Mutex // shared with all writers so lines don't interleave
	dest   *os.File
	buf    strings.Builder
	prefix string // pre-rendered "[name]  " with padding and color
}

func newServiceLogWriters(names []string) (stdout, stderr map[string]*serviceLogWriter) {
	mu := &sync.Mutex{}
	maxLen := 0
	for _, n := range names {
		if len(n) > maxLen {
			maxLen = len(n)
		}
	}
	stdout = make(map[string]*serviceLogWriter, len(names))
	stderr = make(map[string]*serviceLogWriter, len(names))
	for i, name := range names {
		color := serviceLogPalette[i%len(serviceLogPalette)]
		style := lipgloss.NewStyle().Foreground(color).Bold(true)
		errStyle := lipgloss.NewStyle().Foreground(color).Bold(true)
		padding := strings.Repeat(" ", maxLen-len(name)+1)
		prefix := style.Render("["+name+"]") + padding
		stdout[name] = &serviceLogWriter{mu: mu, dest: os.Stdout, prefix: prefix}
		stderr[name] = &serviceLogWriter{mu: mu, dest: os.Stderr, prefix: errStyle.Render("["+name+"]") + padding}
	}
	return stdout, stderr
}

func (w *serviceLogWriter) Write(p []byte) {
	for _, b := range p {
		if b == '\n' {
			w.mu.Lock()
			fmt.Fprintln(w.dest, w.prefix+w.buf.String())
			w.buf.Reset()
			w.mu.Unlock()
		} else {
			w.buf.WriteByte(b)
		}
	}
}

func (w *serviceLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		fmt.Fprintln(w.dest, w.prefix+w.buf.String())
		w.buf.Reset()
	}
}

// runComposeWithAgent orchestrates a docker-compose project on a WendyOS device:
// builds and prepares service images, creates containers, and streams their
// combined output. When a companion wendy.json exists in the
// same directory it is merged to supply Wendy-specific config (entitlements,
// isolation, frameworks) without modifying the compose file.
func runComposeWithAgent(ctx context.Context, conn *grpcclient.AgentConnection, projectDir string, opts runOptions) (retErr error) {
	// A Compose run never advances the activation step past "connect", so
	// name the phase a failure belongs to here (see runPhaseFailure).
	phase := "project setup"
	defer func() { retErr = inRunPhase(phase, retErr) }()
	plan, err := projectservices.PlanCompose(projectDir, opts.env)
	if err != nil {
		return err
	}
	cfg, companion, projectName := plan.Compose, plan.App, plan.ProjectName
	for _, warning := range plan.Warnings {
		cliLogln("warning: %s", warning)
	}
	versionResp, err := agentVersionForRun(ctx, conn)
	if err != nil {
		return inRunPhase("device connection", fmt.Errorf("querying device version: %w", err))
	}
	agentOS := versionResp.GetOs()
	architecture := versionResp.GetCpuArchitecture()
	if architecture == "" {
		architecture = "arm64"
	}
	platform := projectinput.ResolvePlatform("", agentOS, architecture)
	if strings.EqualFold(agentOS, appconfig.PlatformDarwin) {
		if err := rejectUnsupportedMacRunProject("compose", platform); err != nil {
			return err
		}
	}

	if err := cliBuilder.RequireRegistryAuth(ctx, conn); err != nil {
		return err
	}

	regPort := registryPort(agentOS)

	if err := ensureAppleContainerSystemForBuilder(ctx, opts.builder, opts.yes); err != nil {
		return err
	}

	svcCfgs := plan.Configs
	networkConfigs := plan.OrderedConfigs()
	if err := checkRunNetworkModes(versionResp, deviceFlag, networkConfigs...); err != nil {
		return err
	}
	if err := checkAgentEntitlements(versionResp, networkConfigs...); err != nil {
		return err
	}
	if opts.isWatch() && !opts.detach {
		if err := opts.watchState.ensureLogStream(conn, composeWatchAppID(projectName, companion, svcCfgs)); err != nil {
			return err
		}
	}
	printMissingNetworkWarnings(versionResp, networkConfigs...)
	serviceEnvs, svcLifecycleCfgs := plan.Environment, plan.Lifecycle
	portConfigs := append([]*appconfig.AppConfig{companion}, networkConfigs...)
	if err := prepareVMAppPorts(ctx, conn, portConfigs...); err != nil {
		return err
	}

	appLevelCfg := plan.AppLifecycle
	// A compose app has no app-level container, so a companion's top-level
	// hooks.postStart.agent can never run — warn rather than drop it silently.
	// Stage-A ValidateJSON only warns about this when a services map is present,
	// which a compose companion (e.g. Examples/WendyMC/wendy.json) has none of.
	if composeAppLevelAgentHookDropped(appLevelCfg) {
		cliLogln("warning: top-level hooks.postStart.agent is ignored for compose apps (no app-level container exists); declare it under a service's x-wendy.hooks or the companion's services.<name>.hooks")
	}

	// Resolved once for the project: every service lands on this one device,
	// so a cuda: stage in any of them compiles against its GPU architecture.
	gpuArch := composeGPUArch(ctx, projectDir, cfg, conn)
	deviceKey := deviceFingerprintKey(versionResp)
	states := map[string]agentpb.AppRunningState{}
	if opts.watchState != nil || os.Getenv("WENDY_PUSH_SKIP") != "0" {
		states = deviceContainerStates(ctx, conn)
	}
	preserve := map[string]bool{}
	desiredHashes := map[string]string{}
	candidates := map[string]watchServiceCandidate{}

	phase = "build"
	// Prepare each build before starting the parallel scheduler. In particular,
	// compile Stagefiles to their generated Dockerfiles once, while errors can
	// still be attributed directly to the declaring service.
	jobs := make(map[string]composeBuildJob)
	for name, svc := range cfg.Services {
		input, err := plan.BuildInput(projectDir, name)
		if err != nil {
			return projectInputError(err)
		}
		ctxDir, dockerfile := input.Context, input.Dockerfile
		allBuildArgs := plan.BuildArgs(versionResp, opts.debug, input.Arguments, cliBuilder.ApplyDeviceBuildArgHints)
		allBuildArgs, err = mergeBuildArgFlags(allBuildArgs, opts.buildArgs)
		if err != nil {
			return err
		}

		appCfg := svcCfgs[name]
		imageIdentity := normalizeImageRef(svc.Image)
		contentPinned := imageRefContentPinned(svc.Image)
		if ctxDir != "" {
			// Compile a Stagefile (or apply safe in-memory Dockerfile fixes) the
			// same way the single-service path does — docker build itself knows
			// nothing about build.stagefile.yaml.
			sfOpts := append(imagebuild.DebugStagefileOptions(opts.debug), imagebuild.FrameworkStagefileOptions(appCfg.Frameworks)...)
			if dockerfile, err = cliBuilder.ForBuild(ctx).PrepareDockerBuildFile(ctxDir, dockerfile, gpuArch, sfOpts...); err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
			// Only a service with digest-pinned bases can skip its build, so an
			// unpinned one never hashes its context (WDY-3216).
			var inputHash string
			inputHash, contentPinned, err = cliBuilder.PinnedBuildInputHash(ctxDir, dockerfile, platform, imagebuild.ResolvedStagefileBackend(ctx), allBuildArgs, serviceEnvs[name])
			if err != nil && !contentPinned {
				return fmt.Errorf("checking service %s base images: %w", name, err)
			}
			if err != nil {
				return fmt.Errorf("hashing service %s build inputs: %w", name, err)
			}
			if contentPinned {
				// The prepared image name is part of the desired identity. A project
				// directory rename changes the Compose repository even when its source
				// bytes do not, so reusing the old preparation would be unsafe.
				imageIdentity = fmt.Sprintf("localhost:%d/%s-%s:latest@%s", regPort, projectName, name, inputHash)
			}
		}

		restartPolicy := resolveRestartPolicy(opts)
		if restartPolicy.GetMode() == agentpb.RestartPolicyMode_DEFAULT && svc.Restart != "" {
			restartPolicy = composeRestartPolicy(svc.Restart)
		}
		cmd, extraArgs := composeArgv(svc)
		desiredHash, hashErr := composeServiceWatchHash(imageIdentity, appCfg, cmd, extraArgs, restartPolicy, serviceEnvs[name])
		if hashErr == nil && contentPinned {
			desiredHashes[name] = desiredHash
			candidates[name] = watchServiceCandidate{appID: appCfg.AppID, containerName: appCfg.ContainerName(), desiredHash: desiredHash}
		}
		if ctxDir == "" {
			continue // uses pre-built image
		}

		jobs[name] = composeBuildJob{
			contextDir: ctxDir,
			dockerfile: dockerfile,
			repo:       input.Repository,
			buildArgs:  allBuildArgs,
		}
	}

	// Persistent fingerprints skip the expensive local OCI/chunk/device image
	// pipeline for ordinary runs. Watch preservation is stronger: it also leaves
	// an unchanged running container untouched, so merge those services into the
	// build skip set after evaluating the session-scoped watch state.
	skipBuild := planComposeBuildSkips(ctx, conn, deviceKey, desiredHashes, svcCfgs, states)
	if opts.watchState != nil {
		preserve = selectPreservedWatchServices(opts.watchState, deviceKey, candidates, states)
		for name := range preserve {
			skipBuild[name] = true
		}
	}
	for name := range skipBuild {
		delete(jobs, name)
	}
	if n := len(preserve); n > 0 {
		cliLogln("%d of %d Compose services unchanged and running; leaving them untouched.", n, len(cfg.Services))
	} else if n := len(skipBuild); n > 0 {
		cliLogln("%d of %d Compose services unchanged and already on device; skipping image preparation.", n, len(cfg.Services))
	}

	if len(jobs) > 0 {
		// Only a service left to build needs room here or on the device. Compose
		// projects cannot use --build-host, so it is not offered.
		if err := checkRunBuildPrerequisites(ctx, opts.builder, false, versionResp, defaultDoctorDeps()); err != nil {
			return err
		}
		ctx = withDeviceStorage(ctx, versionResp)
		noteEmulatedBuild(platform, false)
	}
	failedBuilds, preparedContent, err := buildComposeServicesParallel(ctx, conn, regPort, agentOS, opts.builder, platform, opts.chunking, jobs, opts.maxConcurrency, opts.quietBuild)
	if err != nil {
		return err
	}
	if len(failedBuilds) > 0 {
		return joinServiceErrors(failedBuilds)
	}
	for name, diffIDs := range preparedContent {
		if desiredHash := desiredHashes[name]; desiredHash != "" && len(diffIDs) > 0 {
			appCfg := svcCfgs[name]
			imagebuild.SaveDeployFingerprint(serviceFingerprintKey(appCfg.AppID, name), deviceKey, imagebuild.DeployFingerprint{
				InputHash:    desiredHash,
				AppVersion:   appCfg.Version,
				LayerDiffIDs: diffIDs,
			})
		}
	}

	cliRestartPolicy := resolveRestartPolicy(opts)

	// Create all containers in dependency order.
	ordered := plan.Ordered
	if len(ordered) > 0 {
		adjustedPreserve := adjustSharedNamespacePreserve(ordered, preserve, svcCfgs[ordered[0]].Isolation)
		if len(adjustedPreserve) < len(preserve) {
			cliLogln("Shared-namespace primary changed; restarting the affected Compose service group.")
		}
		preserve = adjustedPreserve
	}
	preservedLifecycle := preservedServicesInOrder(ordered, preserve)
	if len(preserve) > 0 {
		ordered = filterPreservedServices(ordered, preserve)
		if len(ordered) == 0 {
			cliLogln("All Compose services are unchanged and running; nothing to redeploy.")
			if opts.detach || opts.deploy {
				return nil
			}
		}
	}

	composeCreateRequest := func(name string) (*agentpb.CreateContainerRequest, error) {
		return plan.CreateRequest(name, regPort, cliRestartPolicy)
	}

	if err := validateServicesBeforeReplace(ctx, conn.ContainerService, ordered, composeCreateRequest); err != nil {
		return err
	}

	for _, name := range ordered {
		svc := cfg.Services[name]
		appCfg := svcCfgs[name]

		if warns := projectinput.UnsupportedComposeWarnings(svc); len(warns) > 0 {
			cliLogln("warning: service %q uses unsupported Compose fields (ignored by Wendy): %s",
				name, strings.Join(warns, ", "))
		}

		createReq, err := composeCreateRequest(name)
		if err != nil {
			return err
		}

		cliLogln("Creating container for service %s (%s)...", name, appCfg.ContainerName())
		if err := createContainerWithProgress(ctx, conn.ContainerService, createReq); err != nil {
			return fmt.Errorf("creating container for service %s: %w", name, err)
		}
		cliLogln("Container %s created.", appCfg.ContainerName())
	}

	if opts.deploy {
		cliLogln("All %d service containers created (not started).", len(cfg.Services))
		return nil
	}

	// Start all containers and stream their output concurrently.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// The watch loop owns Ctrl-C for the whole session and leaves the project
	// running when it stops, so a watch cycle must not install its own handler.
	sigCh := make(chan os.Signal, 1)
	if !opts.isWatch() {
		signal.Notify(sigCh, os.Interrupt)
		defer signal.Stop(sigCh)
	}
	go func() {
		select {
		case <-sigCh:
		case <-runCtx.Done():
			return
		}
		// Stop in reverse dependency order.
		stopCtx := context.Background()
		stopped := 0
		fmt.Println()
		for i := len(ordered) - 1; i >= 0; i-- {
			name := ordered[i]
			appCfg := svcCfgs[name]
			cliLogln("Stopping %s...", name)
			// Use AppID (not ContainerName) so StopContainer's label-based lookup
			// finds the container regardless of whether a companion sets ServiceName.
			_, _ = conn.ContainerService.StopContainer(stopCtx, &agentpb.StopContainerRequest{
				AppName: appCfg.AppID,
			})
			stopped++
		}
		cliLogln("Stopped %d service(s).", stopped)
		runCancel()
	}()

	phase = "deploy"
	var runErr error
	if opts.detach {
		runErr = composeStartDetached(ctx, conn, ordered, svcCfgs, projectName)
	} else if opts.isWatch() {
		runErr = composeStartWatch(runCtx, conn, ordered, preservedLifecycle, svcCfgs, svcLifecycleCfgs, appLevelCfg, opts)
	} else {
		// Attached mode: stream output from all containers concurrently with
		// color-coded, column-aligned service name prefixes.
		stdoutWriters, stderrWriters := newServiceLogWriters(ordered)
		runErr = composeStartAndStream(runCtx, runCancel, conn, ordered, svcCfgs, svcLifecycleCfgs, appLevelCfg, stdoutWriters, stderrWriters, opts)
	}
	if runErr != nil {
		return runErr
	}
	if opts.detach {
		if err := opts.reportDetachedRun(ctx, conn, plan.AppID, plan.LifecycleConfigs(ordered)...); err != nil {
			return err
		}
	}
	if ctx.Err() == nil {
		for _, name := range ordered {
			if h := desiredHashes[name]; h != "" {
				appCfg := svcCfgs[name]
				opts.watchState.record(watchServiceKey(deviceKey, appCfg.AppID, name), h)
			}
		}
	}
	return nil
}

// composeStartDetached starts every compose service in dependency order,
// waiting for each Started ack, and returns with the containers left running.
// Each start carries the service's agent-side postStart hook as gRPC metadata,
// so in-container hooks still run on the device.
//
// Detached runs do not wait for readiness or fire host postStart hooks — see
// runPostStartIfReady's doc comment (WDY-2041).
func composeStartDetached(ctx context.Context, conn *grpcclient.AgentConnection, ordered []string, svcCfgs map[string]*appconfig.AppConfig, projectName string) error {
	err := projectservices.Activate(ctx, conn.ContainerService, ordered, svcCfgs, nil, true, func(name string) { cliLogln("Service %s started.", name) })
	if err != nil {
		return deviceRefusalOr(err, "starting Compose services")
	}
	cliLogln("All services running in detached mode.")
	cliLogln("Run 'wendy device logs' to stream logs (filter a service with --app %s-<service>).", projectName)
	return nil
}

// composeStartWatch starts the changed service set and returns after every
// service has confirmed Started and first-successful-deploy lifecycle work has
// settled. Preserved services are not restarted, but any host lifecycle work
// left pending by an earlier canceled or failed attempt is retried. The session
// log stream independently includes services omitted from the start set.
func composeStartWatch(ctx context.Context, conn *grpcclient.AgentConnection, ordered, preservedLifecycle []string, svcCfgs, svcLifecycleCfgs map[string]*appconfig.AppConfig, appLevelCfg *appconfig.AppConfig, opts runOptions) error {
	runner := &serviceHookRunner{conn: conn, opts: opts}
	cycleCtx, cycleCancel := context.WithCancel(ctx)
	defer cycleCancel()
	var wg sync.WaitGroup
	errCh := make(chan error, len(ordered))

	for _, name := range ordered {
		appCfg := svcCfgs[name]
		wg.Add(1)
		go func(serviceName string, cfg, lifecycleCfg *appconfig.AppConfig) {
			defer wg.Done()
			startCtx, cancel := context.WithCancel(cycleCtx)
			defer cancel()
			stream, err := conn.ContainerService.StartContainer(contextWithPostStartAgentHook(startCtx, cfg), &agentpb.StartContainerRequest{
				AppName: cfg.ContainerName(),
			})
			if err != nil {
				errCh <- deviceRefusalOr(err, "starting service "+serviceName)
				return
			}
			if err := awaitStarted(stream); err != nil {
				errCh <- deviceRefusalOr(err, "waiting for service "+serviceName+" start")
				return
			}
			cancel()
			runner.startAsync(cycleCtx, lifecycleCfg)
		}(name, appCfg, svcLifecycleCfgs[name])
	}
	wg.Wait()
	close(errCh)
	var startErrs []error
	for err := range errCh {
		startErrs = append(startErrs, err)
	}
	if err := errors.Join(startErrs...); err != nil {
		cycleCancel()
		runner.reap()
		return err
	}
	if cycleCtx.Err() != nil {
		cycleCancel()
		runner.reap()
		return cycleCtx.Err()
	}
	for _, name := range preservedLifecycle {
		runner.startAsync(cycleCtx, svcLifecycleCfgs[name])
	}
	runner.startAsync(cycleCtx, appLevelCfg)
	if len(ordered) > 0 {
		cliLogln("All services started.")
	}
	runner.reap()
	return cycleCtx.Err()
}

// composeStartAndStream starts all Compose services concurrently and multiplexes
// their output until every stream ends. It prefers AttachContainer and falls
// back to StartContainer when the agent does not support attachment. The caller
// owns Ctrl+C handling and cancels runCtx after stopping the services.
func composeStartAndStream(runCtx context.Context, runCancel context.CancelFunc, conn *grpcclient.AgentConnection, ordered []string, svcCfgs, svcLifecycleCfgs map[string]*appconfig.AppConfig, appLevelCfg *appconfig.AppConfig, stdoutWriters, stderrWriters map[string]*serviceLogWriter, opts runOptions) error {
	runner := &serviceHookRunner{conn: conn, opts: opts}
	appHookCtx, appHookCancel := context.WithCancel(runCtx)
	defer appHookCancel()
	var appName string
	if len(ordered) > 0 && svcCfgs[ordered[0]] != nil {
		appName = svcCfgs[ordered[0]].AppID
	}
	logSub := startRunLogSubscription(runCtx, conn, appName, os.Stdout, runLogStreamWarning)
	defer logSub.stop()

	var wg sync.WaitGroup
	errCh := make(chan error, len(ordered))

	// startedWg gates the app-level fallback on every service having reported
	// Started. Each service goroutine releases it exactly once — on its first
	// Started message, or via the deferred markStarted if its stream dies
	// first — so the fallback goroutine below can never leak.
	var startedWg sync.WaitGroup
	startedWg.Add(len(ordered))

	for _, name := range ordered {
		appCfg := svcCfgs[name]

		wg.Add(1)
		go func(serviceName, containerID string, svcCfg, lifecycleCfg *appconfig.AppConfig) {
			defer wg.Done()
			serviceCtx, serviceCancel := context.WithCancel(runCtx)
			defer serviceCancel()
			defer appHookCancel()
			markStarted := sync.OnceFunc(startedWg.Done)
			defer markStarted()
			outW := stdoutWriters[serviceName]
			errW := stderrWriters[serviceName]
			defer outW.Flush()
			defer errW.Flush()

			// openStart falls back to the server-streaming StartContainer RPC,
			// used when the agent is too old to support AttachContainer. The
			// agent reads the postStart-hook metadata on both RPCs, so the
			// fallback must carry it too.
			openStart := func() (containerOutputStream, error) {
				startStream, startErr := conn.ContainerService.StartContainer(contextWithPostStartAgentHook(runCtx, svcCfg), &agentpb.StartContainerRequest{
					AppName: containerID,
				})
				if startErr != nil {
					return nil, fmt.Errorf("starting service %s: %w", serviceName, startErr)
				}
				return startStream, nil
			}

			var outStream containerOutputStream
			attached := false
			attachStream, streamErr := containerops.AttachOutput(contextWithPostStartAgentHook(runCtx, svcCfg), conn.ContainerService, containerID)
			if streamErr != nil {
				s, err := openStart()
				if err != nil {
					errCh <- err
					return
				}
				outStream = s
			} else {
				outStream = attachStream
				attached = true
			}

			// hookFired guards against a double fire: the Unimplemented→
			// StartContainer fallback below REPLAYS the Started message, so a
			// stream swap must not re-run this service's lifecycle sequence.
			hookFired := false
			gotFirstResponse := false
			for {
				resp, recvErr := outStream.Recv()
				if recvErr == io.EOF {
					return
				}
				if recvErr != nil {
					if runCtx.Err() != nil {
						return
					}
					// Older agents reject AttachContainer with Unimplemented on
					// the first Recv rather than at open/send time; fall back
					// silently to StartContainer.
					if attached && !gotFirstResponse && status.Code(recvErr) == codes.Unimplemented {
						s, err := openStart()
						if err != nil {
							errCh <- err
							return
						}
						outStream = s
						attached = false
						continue
					}
					errCh <- fmt.Errorf("service %s: %w", serviceName, recvErr)
					return
				}
				gotFirstResponse = true
				if resp.GetStarted() != nil && !hookFired {
					// This service's task is running: fire its readiness→
					// announce→postStart sequence on a runner goroutine so a
					// slow or failing probe never stalls this log loop.
					hookFired = true
					markStarted()
					runner.startAsync(serviceCtx, lifecycleCfg)
				}
				if out := resp.GetStdoutOutput(); out != nil {
					outW.Write(out.GetData())
				}
				if out := resp.GetStderrOutput(); out != nil {
					errW.Write(out.GetData())
				}
			}
		}(name, appCfg.ContainerName(), appCfg, svcLifecycleCfgs[name])
	}

	// App-level fallback: fires once after every service has reported Started
	// (or its stream has died). Registered on the runner (reaped after the
	// stream teardown), NOT on wg — so wg.Wait() below returns as soon as the
	// streams end, and the teardown's runCancel() then cancels an in-flight
	// readiness wait so the hook is SUPPRESSED at natural stream end rather
	// than fired onto a stack that has already exited (mirrors multibuild).
	// No deadlock: by the time reap() runs, every stream goroutine has exited
	// and released startedWg via its deferred markStarted, and runCtx is
	// canceled, so this goroutine's startedWg.Wait() and any readiness wait
	// both return promptly.
	runner.spawn(func() {
		startedWg.Wait()
		if runCtx.Err() == nil {
			runner.runOne(appHookCtx, runCtx, appLevelCfg)
		}
	})

	cliLogln("All services started.")

	wg.Wait()

	// The run has ended (streams closed, or Ctrl+C already canceled runCtx).
	// Capture the interrupt state first, then cancel to abort in-flight
	// readiness waits and kill tracked cli-hook children, and reap so no hook
	// goroutine or child outlives this call — mirroring run.go's
	// `runCancel(); postStartCmd.Wait()`.
	interrupted := runCtx.Err() != nil
	runCancel()
	runner.reap()

	select {
	case err := <-errCh:
		if !interrupted {
			return err
		}
	default:
	}

	if !interrupted {
		cliLogln("\nAll services stopped.")
	}
	return nil
}
