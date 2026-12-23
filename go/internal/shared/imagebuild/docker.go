package imagebuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildargs"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/optimize"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// StagefileSourceName is the canonical Stagefile source filename. A project may
// also carry variants ("prod.stagefile.yaml"); stagefile.SourceNames enumerates
// the whole family and this one is the member every picker prefers.
const StagefileSourceName = stagefile.SourceName

const GeneratedDockerfileName = projectinput.GeneratedDockerfileName

// GeneratedDockerignoreName is the ignore file BuildKit pairs with
// generatedDockerfileName (per-Dockerfile <name>.dockerignore precedence),
// letting the Stagefile compiler's derived allowlist apply without touching a
// user-authored .dockerignore.
const GeneratedDockerignoreName = GeneratedDockerfileName + ".dockerignore"

// GeneratedBuildFileFor returns the compiled-Dockerfile filename for a Stagefile
// source, and the .dockerignore BuildKit pairs with it.
//
// The canonical source keeps the historical bare "Dockerfile.generated" — users
// have it in .gitignore and CI globs — while each variant gets its own
// "Dockerfile.generated.<variant>". Distinct names are not cosmetic: compose
// routinely points several services at ONE build context with different build
// files, so two variants compiling into a shared context would otherwise race
// to overwrite a single artifact and could build each other's Dockerfile.
func GeneratedBuildFileFor(source string) (dockerfileName, dockerignoreName string) {
	variant, ok := stagefile.SourceVariant(source)
	if !ok || stagefile.IsCanonicalSourceName(source) {
		return GeneratedDockerfileName, GeneratedDockerignoreName
	}
	name := GeneratedDockerfileName + "." + variant
	return name, name + ".dockerignore"
}

// StagefileSourceForGenerated inverts generatedBuildFileFor: given a compiled
// build file it names the Stagefile that would have produced it. ok is false for
// anything outside the generated namespace.
//
// It answers from the filename alone, so "Dockerfile.generated" maps back to the
// canonical Stagefile even when this particular copy came from the auto-fix path
// instead. Callers (nativeBuildEligibility) then fail to read that source and
// bail, which is the same answer they gave before variants existed.
func StagefileSourceForGenerated(name string) (string, bool) {
	base := filepath.Base(name)
	if base == GeneratedDockerfileName {
		return StagefileSourceName, true
	}
	variant, found := strings.CutPrefix(base, GeneratedDockerfileName+".")
	if !found {
		return "", false
	}
	source := variant + ".stagefile.yaml"
	if !stagefile.IsSourceName(source) {
		return "", false
	}
	return source, true
}

// WriteGeneratedFile writes data to path only when the current content
// differs, via a same-directory temp file + rename. The rename keeps
// concurrent readers (parallel service builds sharing a context dir, buildx
// reading .dockerignore at context-send time) from ever observing a
// truncated file, and skipping the no-op write matters for `wendy watch`:
// these files live inside the watched root, and rewriting identical bytes on
// every build would re-trigger the watcher mid-deploy.
func WriteGeneratedFile(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// neighborExecCommandContext is an overridable wrapper around exec.CommandContext
// used by neighbor-table helpers. Tests can replace this variable to stub
// command execution and outputs.
var neighborExecCommandContext = exec.CommandContext

var (
	ImageBuilderCommandContext = exec.CommandContext
	ImageBuilderLookPath       = exec.LookPath
	ImageBuilderHostGOOS       = func() string { return runtime.GOOS }
	ImageBuilderHostGOARCH     = func() string { return runtime.GOARCH }
)

const (
	ImageBuilderDocker         = buildpreflight.DockerBuilder
	ImageBuilderAppleContainer = buildpreflight.AppleBuilder
	ImageBuilderBuildkit       = buildpreflight.BuildkitBuilder
)

func ImageBuilderWasExplicit(builder string) bool { return buildpreflight.Explicit(builder) }

func ShouldAutoAttemptAppleContainerBuilder() bool {
	return buildpreflight.AutoApple(ImageBuilderHostGOOS(), ImageBuilderHostGOARCH())
}

func LogAppleContainerFallback(w io.Writer, _ error) {
	fmt.Fprintln(w, "[WARN] Apple Container unavailable or failed; falling back to Docker. Use --builder apple-container to require Apple Container.")
}

// RedactBuildArgsForLog returns a copy of a builder command's args with every
// --build-arg value masked (the key is kept for debugging). Build-arg values
// can carry secrets, and these command lines are written to stderr and, under
// --quiet/`wendy watch`, buffered to disk — so they must never contain raw
// values.
func RedactBuildArgsForLog(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out)-1; i++ {
		if out[i] == "--build-arg" {
			if k, _, ok := strings.Cut(out[i+1], "="); ok && k != "" {
				out[i+1] = k + "=<redacted>"
			}
		}
	}
	return out
}

func registryImageUsesLoopbackRegistry(image string) bool {
	registry, _, ok := strings.Cut(image, "/")
	if !ok || registry == "" {
		return false
	}
	return RegistryAddrUsesLoopback(registry)
}

func RegistryAddrUsesLoopback(registry string) bool {
	host := registry
	if splitHost, _, err := net.SplitHostPort(registry); err == nil {
		host = splitHost
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		// Do not resolve arbitrary hostnames here; Apple Container plaintext
		// pushes are allowed only to local addresses emitted by Wendy helpers.
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback()
}

func AppleContainerPushScheme(registryImage string) (string, error) {
	if !registryImageUsesLoopbackRegistry(registryImage) {
		registry, _, _ := strings.Cut(registryImage, "/")
		return "", failuref(ErrRegistryAuth, "Apple Container builder refuses plaintext push to non-loopback registry %q; use --builder docker", registry)
	}
	return "http", nil
}

// The device may have authenticated with a different organization than the
// first stored CLI credential. Use the same client identity and CA for its registry.
func (builderHost *Builder) registryCertForConnection(conn *grpcclient.AgentConnection) *config.CertificateInfo {
	if conn.CertInfo != nil {
		return conn.CertInfo
	}
	return builderHost.Certificate()
}

// RequireRegistryAuth checks whether the device's registry requires mTLS
// authentication and verifies the CLI has the necessary certs.
// Returns an error if the device is provisioned but no CLI certs are available.
func (builderHost *Builder) RequireRegistryAuth(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if strings.HasPrefix(conn.Host, "unix:") {
		// A container with the admin entitlement reaches the agent over its
		// socket with no client certificates; the socket is its credential.
		// If a registry push is ever really needed over the socket, it fails
		// with its own error.
		return nil
	}
	resp, err := conn.ProvisioningService.IsProvisioned(ctx, &agentpb.IsProvisionedRequest{})
	if err != nil {
		return nil // can't determine provisioning status; let the push fail naturally
	}
	if _, ok := resp.GetResponse().(*agentpb.IsProvisionedResponse_Provisioned); ok {
		if builderHost.registryCertForConnection(conn) == nil {
			return failuref(ErrRegistryAuth, "device is provisioned and its registry requires mTLS authentication.\nRun 'wendy auth login' to obtain client certificates before deploying")
		}
	}
	return nil
}

// Device-reported build-arg hints (see applyDeviceBuildArgHints) are meant to be
// clean identifier/version tokens, never free text, so they keep a narrow
// allowlist. It lets an unmappable agent fallback like "L4T 38.2.0" (note the
// space) be dropped with a warning instead of injected as a bogus version.
// User-authored build args are NOT held to this — see validateBuildArgPair.
var validBuildArgHintValueRe = regexp.MustCompile(`^[A-Za-z0-9_.-]*$`)

func (builderHost *Builder) ValidateDockerfileName(name string) error {
	return builderHost.InputError(projectinput.ValidateDockerfileName(name))
}

// ValidateBuildArgPair gates a KEY=VALUE build arg headed for a builder CLI.
// The rules live in shared/buildargs because the agent's remote build service
// must apply the same ones to what a client sends — see that package for why
// each rejection exists.
func ValidateBuildArgPair(key, value string) error {
	return buildargs.ValidatePair(key, value)
}

// ApplyDeviceBuildArgHints injects the optional device/GPU build-arg hints the
// agent reports (WENDY_DEVICE_TYPE, WENDY_HAS_GPU, WENDY_GPU_VENDOR,
// WENDY_JETPACK_VERSION, WENDY_JETPACK_MAJOR, WENDY_CUDA_VERSION) into
// buildArgs. Each hint is only set when the agent reports it, so Dockerfiles
// keep their own ARG defaults on older agents. These are meant to be clean
// identifier/version tokens, so a hint that isn't one (validBuildArgHintValueRe)
// is skipped with a warning rather than injected — e.g. a Jetson running an L4T
// release the agent's JetPack table doesn't map reports a fallback like
// "L4T 38.2.0", whose space fails the token check, so it is dropped and the
// Dockerfile keeps its ARG default instead of receiving a bogus version.
func (builderHost *Builder) ApplyDeviceBuildArgHints(buildArgs map[string]string, versionResp *agentpb.GetAgentVersionResponse) {
	setHint := func(key, value string) {
		if value == "" {
			return
		}
		// A hint must be a clean identifier/version token AND clear the build-arg
		// safety gate. Anything else — an unmappable "L4T 38.2.0" fallback, say —
		// is skipped with a warning rather than injected as a bogus hint or left to
		// abort the deploy at the final build-arg check.
		if !validBuildArgHintValueRe.MatchString(value) {
			builderHost.Log("Warning: ignoring device-reported build arg %s=%q: not a clean identifier/version token", key, value)
			return
		}
		if err := ValidateBuildArgPair(key, value); err != nil {
			builderHost.Log("Warning: ignoring device-reported build arg %s=%q: %v", key, value, err)
			return
		}
		buildArgs[key] = value
	}
	setHint("WENDY_DEVICE_TYPE", versionResp.GetDeviceType())
	// WENDY_HAS_GPU is a formatted bool, always allowlist-safe; only set it when
	// the optional field is present so older agents preserve the ARG default.
	if versionResp.HasGpu != nil {
		buildArgs["WENDY_HAS_GPU"] = fmt.Sprintf("%t", versionResp.GetHasGpu())
	}
	// A new agent lists every GPU, so a non-empty list without a cuda backend
	// suppresses the legacy vendor hint. An empty list is an older agent (or a
	// host with no GPU, where the vendor hint is empty anyway).
	hasCUDA := strings.EqualFold(versionResp.GetGpuVendor(), "nvidia")
	if gpus := versionResp.GetGpuCapabilities(); len(gpus) > 0 {
		hasCUDA = false
		for _, gpu := range gpus {
			for _, backend := range gpu.GetComputeBackends() {
				if backend == "cuda" {
					hasCUDA = true
				}
			}
		}
	}
	buildArgs["WENDY_HAS_CUDA"] = fmt.Sprintf("%t", hasCUDA)
	setHint("WENDY_GPU_VENDOR", versionResp.GetGpuVendor())
	setHint("WENDY_JETPACK_VERSION", versionResp.GetJetpackVersion())
	// Coarse major ("7" from "7.2") to aid in per-generation image selection
	setHint("WENDY_JETPACK_MAJOR", jetpackMajor(versionResp.GetJetpackVersion()))
	setHint("WENDY_CUDA_VERSION", versionResp.GetCudaVersion())
}

func jetpackMajor(version string) string {
	major, _, _ := strings.Cut(version, ".")
	if _, err := strconv.Atoi(major); err != nil {
		return "" // empty, or an unmapped "L4T 39.2.0" fallback — not a clean major
	}
	return major
}

func SortedValidatedBuildArgKeys(buildArgs map[string]string) ([]string, error) {
	return buildargs.SortedValidatedKeys(buildArgs)
}

func (builderHost *Builder) ConfinedDockerfilePath(base, dockerfile string) (string, error) {
	file, err := projectinput.ConfinedDockerfilePath(base, dockerfile)
	return file, builderHost.InputError(err)
}

// PrepareDockerBuildFile makes sure dockerfile is ready to hand to the
// actual image builder, without ever modifying a real, user-authored
// Dockerfile on disk:
//
//   - If dockerfile is a Stagefile (any variant), it's compiled via the
//     stagefile package into that variant's generated Dockerfile (plus its
//     paired ".dockerignore") — see generatedBuildFileFor.
//   - Otherwise, if any purely-additive `wendy project optimize` fix
//     applies to it (see optimize.SafeAutoApplyFindings), the fixed text is
//     written to "Dockerfile.generated" and that name is returned instead.
//   - If neither applies, dockerfile is returned unchanged.
//
// Every branch writes into the "Dockerfile.generated*" namespace, which
// projectinput.IsGeneratedBuildFileName excludes from re-entering detection as a rival build
// file, so one exclusion covers all origins.
func (builderHost *Builder) PrepareDockerBuildFile(dir, dockerfile, gpuArch string, sfOpts ...stagefile.Option) (string, error) {
	if stagefile.IsSourceName(dockerfile) {
		return builderHost.CompileStagefile(dir, dockerfile, gpuArch, sfOpts...)
	}
	return ApplySafeOptimizeFixes(dir, dockerfile)
}

// DebugStagefileOptions is the Stagefile compile options implied by --debug:
// build swift and rust stages unoptimized so the deployed binary is debuggable.
// Without the flag it returns nothing, leaving whatever profile the Stagefile
// declares (which itself defaults to release) untouched.
func DebugStagefileOptions(debug bool) []stagefile.Option {
	if !debug {
		return nil
	}
	return []stagefile.Option{stagefile.WithBuildProfile(stagefile.BuildProfileDebug)}
}

// FrameworkStagefileOptions translates runtime framework configuration into
// compiler inputs. The project declares ROS 2 once in wendy.json; Stagefile
// then supplies the matching middleware package instead of making every
// service repeat Wendy's resolved distro/RMW choice in install.apt.
func FrameworkStagefileOptions(frameworks *appconfig.FrameworksConfig) []stagefile.Option {
	if frameworks == nil || frameworks.ROS2 == nil {
		return nil
	}
	return Ros2StagefileOptions(frameworks.ROS2)
}

func Ros2StagefileOptions(ros2 *appconfig.ROS2Config) []stagefile.Option {
	if ros2 == nil {
		return nil
	}
	return []stagefile.Option{stagefile.WithROS2Runtime(ros2.ResolvedDistro(), ros2.ResolvedRMW())}
}

// ResolveGPUArch answers which GPU architecture a build in dir targets, or ""
// when the question doesn't arise.
//
// The device is the authority. A project deploys to whatever board is in front
// of it, so the architecture is a property of this build and not something a
// Stagefile could state without pinning itself to one board. flagArch is the
// escape hatch for building with no device attached (CI, plain `wendy build`).
//
// Nothing is asked of the device unless dir's Stagefile actually declares a
// cuda: stage — an ordinary build must not pay an RPC for a question it does
// not have.
func ResolveGPUArch(ctx context.Context, dir, flagArch string, conn *grpcclient.AgentConnection) string {
	return ResolveGPUArchForDirs(ctx, []string{dir}, flagArch, conn)
}

// ResolveGPUArchForDirs is resolveGPUArch across several build contexts — the
// services of a multi-service or compose project, which share one device and
// therefore one architecture. The device is asked at most once no matter how
// many services there are, and not at all unless one of them declares cuda:.
func ResolveGPUArchForDirs(ctx context.Context, dirs []string, flagArch string, conn *grpcclient.AgentConnection) string {
	if flagArch != "" {
		return flagArch
	}
	if conn == nil {
		return ""
	}
	needed := false
	for _, d := range dirs {
		if stagefile.NeedsGPUTarget(d) {
			needed = true
			break
		}
	}
	if !needed {
		return ""
	}
	resp, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		// Deliberately not fatal. The compiler is where "a GPU stage needs a
		// target" is enforced, and its error names the fix; failing here would
		// replace that with a transport error that doesn't.
		return ""
	}
	return resp.GetGpuArch()
}

// CompileStagefile compiles the named Stagefile in dir into a real Dockerfile,
// writing that source's generated Dockerfile and paired .dockerignore into dir
// and returning the generated Dockerfile's filename.
func (builderHost *Builder) CompileStagefile(dir, source, gpuArch string, sfOpts ...stagefile.Option) (string, error) {
	generatedName, generatedIgnoreName := GeneratedBuildFileFor(source)
	// A download with no sha256 in the Stagefile is pinned by fetching it
	// once, here, inline in the build. For model weights that is minutes of
	// silence on the first build, so say which URL is being pinned rather
	// than let it look like a hang.
	//
	// sfOpts comes last so a caller-supplied override (--debug's build profile)
	// wins over the defaults assembled here.
	opts := append([]stagefile.Option{
		stagefile.WithSource(source),
		stagefile.WithGPUArch(gpuArch),
		stagefile.WithProgress(func(url string) {
			builderHost.Notice("pinning download %s (first build only; writes its sha256 to %s)", url, stagefile.LockName(source))
		}),
	}, sfOpts...)
	defer lockGeneratedFiles(dir, generatedName)()
	dockerfileText, dockerignoreText, err := stagefile.CompileFile(dir, "", opts...)
	if err != nil {
		return "", fmt.Errorf("compiling %s: %w", source, err)
	}
	if err := WriteGeneratedFile(filepath.Join(dir, generatedName), []byte(dockerfileText)); err != nil {
		return "", fmt.Errorf("writing %s: %w", generatedName, err)
	}
	// BuildKit prefers <dockerfile>.dockerignore over .dockerignore for the
	// file passed via -f, so the derived allowlist rides along without ever
	// touching (or destroying) a user-authored .dockerignore in the project.
	//
	// That precedence is also why an empty derivation must leave no file behind
	// rather than write one: winning the precedence with a file that ignores
	// nothing would disable the project's own .dockerignore. An earlier build of
	// the same project may have written one, so remove it rather than assume
	// absence.
	ignorePath := filepath.Join(dir, generatedIgnoreName)
	if dockerignoreText == "" {
		if err := os.Remove(ignorePath); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("removing stale %s: %w", generatedIgnoreName, err)
		}
	} else if err := WriteGeneratedFile(ignorePath, []byte(dockerignoreText)); err != nil {
		return "", fmt.Errorf("writing %s: %w", generatedIgnoreName, err)
	}
	builderHost.RememberStagefileLLBPlan(dir, generatedName, source, opts)
	return generatedName, nil
}

// ApplySafeOptimizeFixes runs the `wendy project optimize` analyzers against
// the Dockerfile at dir/dockerfile and, if any purely-additive fix applies
// (see optimize.SafeAutoApplyFindings — never npm-ci or a debug->release
// swap, both of which can change build outcome or behavior), writes the
// fixed text to "Dockerfile.generated" and returns that name. The real
// dockerfile on disk is never modified. Returns dockerfile unchanged if
// there's nothing to fix, or on any analysis error — this never blocks a
// build over a static-analysis problem.
func ApplySafeOptimizeFixes(dir, dockerfile string) (string, error) {
	cfg, _ := optimize.LoadConfig(dir)
	fixed, ok := optimize.OptimizedDockerfile(dir, dockerfile, cfg)
	if !ok {
		return dockerfile, nil
	}
	defer lockGeneratedFiles(dir, GeneratedDockerfileName)()
	if err := WriteGeneratedFile(filepath.Join(dir, GeneratedDockerfileName), fixed); err != nil {
		return dockerfile, nil
	}
	// A leftover Stagefile-derived allowlist (from a since-deleted
	// build.stagefile.yaml) would silently shrink this build's context via
	// BuildKit's per-Dockerfile ignore precedence — the auto-fixed copy must
	// build with the same ignore rules as the original Dockerfile.
	_ = os.Remove(filepath.Join(dir, GeneratedDockerignoreName))
	return GeneratedDockerfileName, nil
}

func (builderHost *Builder) ResolveDockerfile(cwd, requested string, interactive bool, gpuArch string, sfOpts ...stagefile.Option) (string, error) {
	if requested != "" {
		if err := builderHost.ValidateDockerfileName(requested); err != nil {
			return "", err
		}
		if _, err := builderHost.ConfinedDockerfilePath(cwd, requested); err != nil {
			return "", err
		}
		// An explicitly named Dockerfile is handed to the builder verbatim —
		// "build exactly what I named" — but a Stagefile is not a Dockerfile, so
		// naming one still has to go through the compiler. Without this the
		// builder would receive the YAML source as its -f argument.
		//
		// sfOpts is forwarded here for the same reason the detection path below
		// forwards it: --debug has to reach a Stagefile the user named as much as
		// one the picker found, or `--dockerfile prod.stagefile.yaml --debug`
		// would quietly produce a release build.
		if stagefile.IsSourceName(requested) {
			return builderHost.CompileStagefile(cwd, requested, gpuArch, sfOpts...)
		}
		return requested, nil
	}

	dockerfiles := projectinput.OptionsForType(projectinput.BuildOptions(cwd), "docker")
	if len(dockerfiles) == 0 {
		return "", nil
	}
	selection, err := projectinput.SelectBuild(dockerfiles, "", "", interactive)
	if err != nil {
		return "", err
	}
	selected := selection.Selected
	if selected == nil {
		selected, err = builderHost.Select(selection.Choices, "Select a container build file")
		if err != nil {
			return "", err
		}
	}
	if _, err := builderHost.ConfinedDockerfilePath(cwd, selected.File); err != nil {
		return "", err
	}
	file, err := builderHost.PrepareDockerBuildFile(cwd, selected.File, gpuArch, sfOpts...)
	if err == nil && selection.Defaulted {
		builderHost.Notice("multiple container build files detected; using %q. Use --dockerfile to select explicitly.", file)
	}
	return file, err
}

func GeneratePythonDockerfile(dir string, debug bool) (string, error) {
	dockerfilePath := filepath.Join(dir, "Dockerfile")
	base, err := pythonDockerBase(dir)
	if err != nil {
		return "", err
	}

	// Determine if requirements.txt exists.
	hasRequirements := false
	if _, err := os.Stat(filepath.Join(dir, "requirements.txt")); err == nil {
		hasRequirements = true
	}

	// Determine the entry point: look for app.py, main.py, or fall back.
	entryPoint := "app.py"
	for _, candidate := range []string{"app.py", "main.py"} {
		if _, err := os.Stat(filepath.Join(dir, candidate)); err == nil {
			entryPoint = candidate
			break
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "FROM python:%s-slim\n", base)
	sb.WriteString("WORKDIR /app\n")
	if hasRequirements {
		sb.WriteString("COPY requirements.txt .\n")
		sb.WriteString("RUN pip install --no-cache-dir -r requirements.txt\n")
	}
	if debug {
		sb.WriteString("RUN pip install --no-cache-dir debugpy\n")
	}
	sb.WriteString("COPY . .\n")
	sb.WriteString(fmt.Sprintf("CMD [\"python\", \"%s\"]\n", entryPoint))

	if err := os.WriteFile(dockerfilePath, []byte(sb.String()), 0o644); err != nil {
		return "", fmt.Errorf("writing generated Dockerfile: %w", err)
	}

	return dockerfilePath, nil
}

func BuildSwiftContainerImage(ctx context.Context, dir, product, registryAddr, architecture string, swiftUseMTLS, debug bool, toolchainStdout, toolchainStderr io.Writer) error {
	if err := ensureContainerPlugin(ctx, dir, toolchainStdout, toolchainStderr); err != nil {
		return err
	}

	sdk, err := swifttoolchain.FindSwiftSDK(ctx, architecture, toolchainStdout, toolchainStderr)
	if err != nil {
		return err
	}

	// Build release by default so on-device apps are optimized; debug only on
	// explicit opt-in (matches the native swift-build path). The container plugin
	// builds with `configuration: .inherit`, i.e. whatever `swift package` is told
	// here — without this it defaulted to debug, shipping unoptimized binaries
	// (e.g. a software renderer ran ~30x slower on device).
	buildConfig := "release"
	if debug {
		buildConfig = "debug"
	}

	// registryAddr is always a plain-HTTP address: either the device's own
	// unprovisioned registry or a local proxy that handles TLS on our behalf.
	swiftArgs := []string{
		"package",
		"-c", buildConfig,
		"--swift-sdk=" + sdk,
		"--allow-network-connections=all",
		"build-container-image",
		"--from=swift:" + swifttoolchain.DefaultVersion + "-slim",
		"--product=" + product,
		"--repository=" + registryAddr + "/" + strings.ToLower(product),
		"--architecture=" + architecture,
	}
	if !swiftUseMTLS {
		swiftArgs = append(swiftArgs, "--allow-insecure-http=destination")
	}

	cmd := swifttoolchain.SwiftCommandContext(ctx, swiftArgs...)
	cmd.Dir = dir
	cmd.Stdout = toolchainStdout
	cmd.Stderr = toolchainStderr

	if err := buildprocess.Run(ctx, cmd); err != nil {
		return failuref(ErrBuildFailed, "swift build-container-image failed: %w", err)
	}
	return nil
}

const containerPluginMinVersion = "1.3.0"

// ensureContainerPlugin checks that swift-container-plugin is available as a
// package plugin in the given project directory. If not, it automatically adds
// the dependency using `swift package add-dependency`.
func ensureContainerPlugin(ctx context.Context, dir string, toolchainStdout, toolchainStderr io.Writer) error {
	cmd := swifttoolchain.SwiftCommandContext(ctx, "package", "plugin", "--list")
	cmd.Dir = dir
	out, err := buildprocess.Output(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to list Swift package plugins: %w", err)
	}

	if strings.Contains(string(out), "build-container-image") {
		return nil
	}

	if toolchainStdout != nil {
		fmt.Fprintln(toolchainStdout, "Adding swift-container-plugin dependency...")
	}
	add := swifttoolchain.SwiftCommandContext(ctx, "package", "add-dependency",
		"https://github.com/apple/swift-container-plugin", "--from", containerPluginMinVersion)
	add.Dir = dir
	add.Stdout = toolchainStdout
	add.Stderr = toolchainStderr
	if err := buildprocess.Run(ctx, add); err != nil {
		return fmt.Errorf("failed to add swift-container-plugin dependency: %w", err)
	}

	return nil
}

// ensureBuildxBuilder ensures a buildx builder with the docker-container driver
// exists and returns its name plus the effective registry address to use in
// image references. For IPv6 addresses, a hostname alias is configured inside
// the builder container to avoid brackets that break the TOML parser.
func (builderHost *Builder) ensureBuildxBuilder(ctx context.Context, registryAddr string, useMTLS bool, w io.Writer) (builderName, effectiveAddr string, err error) {
	ensureBuildxBuilderMu.Lock()
	defer ensureBuildxBuilderMu.Unlock()

	if err := builderHost.EnsureDocker(ctx); err != nil {
		return "", "", err
	}
	// Use separate builders for mTLS and plaintext so switching between
	// provisioned and unprovisioned devices doesn't recreate builders.
	const containerCertDir = "/etc/buildkit/certs"

	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("finding home directory: %w", err)
	}
	configDir := filepath.Join(home, ".cache", "wendy")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return "", "", fmt.Errorf("creating config directory: %w", err)
	}

	// For IPv6 addresses (contain brackets), use a hostname alias to avoid
	// ']' in the TOML config — the go-toml v1 parser used by both docker
	// buildx and buildkitd rejects ']' in table-header keys.
	effectiveAddr, ipv6IP := SplitIPv6RegistryAddr(registryAddr)

	if !useMTLS {
		builderName, err = EnsurePlaintextBuilder(ctx, configDir, effectiveAddr, w)
	} else {
		builderName, err = builderHost.EnsureMTLSBuilder(ctx, configDir, effectiveAddr, containerCertDir, w)
	}
	if err != nil {
		return "", "", err
	}

	// Add a /etc/hosts entry inside the builder container so it can resolve
	// the alias to the real IPv6 address.
	if ipv6IP != "" {
		containerName := "buildx_buildkit_" + builderName + "0"
		hostsCmd := exec.CommandContext(ctx, "docker", "exec", containerName, "sh", "-c",
			fmt.Sprintf("if grep -q ' wendy-registry' /etc/hosts; then sed -i 's/^[^#]* wendy-registry$/%s wendy-registry/' /etc/hosts; else printf '\\n%s wendy-registry\\n' >> /etc/hosts; fi", ipv6IP, ipv6IP))
		if out, cmdErr := buildprocess.CombinedOutput(ctx, hostsCmd); cmdErr != nil {
			return "", "", fmt.Errorf("adding hosts entry to builder: %s: %w", string(out), cmdErr)
		}
	}

	return builderName, effectiveAddr, nil
}

// OCIBuilderName is the buildx builder used for OCI-layout export builds.
func OCIBuilderName() string {
	base := os.Getenv("WENDY_BUILDX_BUILDER")
	if base == "" {
		base = "wendy"
		if _, selection := DockerSelection(); selection != "" {
			sum := sha256.Sum256([]byte(selection))
			base += "-" + hex.EncodeToString(sum[:6])
		}
	}
	return base + "-oci"
}

// EnsureOCIExportBuilder ensures a dedicated buildx builder for OCI-layout
// export exists and is running, returning its name. Unlike the registry
// builders it needs NO registry config — OCI export never pushes to a registry
// and pulls base images over the public network — so once created it is reused
// across runs with only a lightweight bootstrap check. This avoids the per-run
// config-inject/restart cycle the registry builder pays because its buildkitd
// config embeds the per-run dynamic registry-proxy port (which changes every
// invocation, forcing a reconfigure each time).
func (builderHost *Builder) EnsureOCIExportBuilder(ctx context.Context, w io.Writer) (string, error) {
	ensureBuildxBuilderMu.Lock()
	defer ensureBuildxBuilderMu.Unlock()

	builderName := OCIBuilderName()

	// Fast path: if the builder's buildkit container is already running, then the
	// daemon is up, the builder exists, and it is bootstrapped — so we can skip
	// the `docker version` check and both `docker buildx inspect` calls, which
	// together cost ~200-280ms of pure verification overhead on every build. The
	// docker-container driver names the container buildx_buildkit_<name>0; a plain
	// `docker inspect` is far cheaper than `docker buildx inspect` (no buildx
	// plugin load, no buildkit gRPC handshake). On any miss we fall through to the
	// full robust path below.
	if OCIBuilderRunningForUser(ctx, builderName) {
		return builderName, nil
	}

	if err := builderHost.EnsureDocker(ctx); err != nil {
		return "", err
	}

	exists := buildprocess.Run(ctx, ImageBuilderCommandContext(ctx, "docker", "buildx", "inspect", builderName)) == nil
	if !exists {
		fmt.Fprintf(w, "[buildx] creating OCI-export builder %q\n", builderName)
		cmd := ImageBuilderCommandContext(ctx, "docker", "buildx", "create",
			"--name", builderName,
			"--driver", "docker-container",
			"--driver-opt", "network=host",
		)
		if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
			if missing := buildxMissingError(ctx); missing != nil {
				return "", missing
			}
			return "", fmt.Errorf("creating buildx builder %q: %s: %w", builderName, string(out), err)
		}
	}

	// Ensure the builder is running and bootstrapped. This is cheap when it is
	// already up and, crucially, performs no config injection or container
	// restart; on a cold builder it pulls the BuildKit image inline, which
	// bootstrapOCIBuilder bounds and streams to w so the wait isn't silent.
	if err := BootstrapOCIBuilder(ctx, builderName, w); err != nil {
		return "", err
	}
	return builderName, nil
}

// OCIBuilderRunningForUser is ensureOCIExportBuilder's fast-path test: the
// builder's buildkit container is running AND this user's buildx store has the
// builder. The container lives on the Docker daemon, shared by every account
// that uses it, but builder registrations are per user, so another account's
// running container proves nothing here: building with `--builder` would fail
// with `no builder "<name>" found`. A file check keeps the fast path cheap.
func OCIBuilderRunningForUser(ctx context.Context, builderName string) bool {
	if !buildxBuilderRegistered(builderName) {
		return false
	}
	containerName := "buildx_buildkit_" + builderName + "0"
	out, err := buildprocess.Output(ctx, ImageBuilderCommandContext(ctx, "docker", "inspect", "-f", "{{.State.Running}}", containerName))
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// buildxBuilderRegistered reports whether builderName is in the buildx store
// the CLI's own buildx commands use: $BUILDX_CONFIG, else $DOCKER_CONFIG/buildx,
// else ~/.docker/buildx.
func buildxBuilderRegistered(builderName string) bool {
	store := os.Getenv("BUILDX_CONFIG")
	if store == "" {
		dockerConfig := os.Getenv("DOCKER_CONFIG")
		if dockerConfig == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return false
			}
			dockerConfig = filepath.Join(home, ".docker")
		}
		store = filepath.Join(dockerConfig, "buildx")
	}
	_, err := os.Stat(filepath.Join(store, "instances", builderName))
	return err == nil
}

// OCIBuilderBootstrapTimeout bounds `docker buildx inspect --bootstrap`: a cold
// start pulls the BuildKit image (minutes, not seconds), but a wedged daemon
// must not stall the deploy forever. Package var so tests can shrink it.
var OCIBuilderBootstrapTimeout = 3 * time.Minute

// BootstrapOCIBuilder runs `docker buildx inspect --bootstrap` for builderName,
// streaming its output to w as it arrives — a cold builder pulls the BuildKit
// image inline with this call, so without live output the wait looks like a
// hang — while also buffering it for error context. ociBuilderBootstrapTimeout
// bounds the wait so a wedged Docker daemon cannot stall the deploy forever.
func BootstrapOCIBuilder(ctx context.Context, builderName string, w io.Writer) error {
	fmt.Fprintf(w, "[buildx] bootstrapping builder %q (a cold start pulls the BuildKit image; this can take a few minutes)\n", builderName)

	bootstrapCtx, cancel := context.WithTimeout(ctx, OCIBuilderBootstrapTimeout)
	defer cancel()

	var buf bytes.Buffer
	// Stdout and Stderr are set to the *same* MultiWriter value (not two
	// separate io.MultiWriter calls) so os/exec recognizes them as equal and
	// combines them into a single pipe/copy goroutine — the same trick
	// CombinedOutput relies on — avoiding concurrent, unsynchronized writes
	// into buf from interleaved stdout/stderr output.
	mw := io.MultiWriter(w, &buf)
	cmd := ImageBuilderCommandContext(bootstrapCtx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
	cmd.Stdout = mw
	cmd.Stderr = mw
	if err := buildprocess.Run(ctx, cmd); err != nil {
		// Only claim *our* bootstrap timeout fired if the parent ctx is still
		// alive: bootstrapCtx also reports DeadlineExceeded when an ancestor
		// context's own deadline expires first (ctx.Err() != nil in that case),
		// and blaming that on the bootstrap would misattribute the failure.
		// Plain Ctrl+C is unaffected — that propagates context.Canceled, not
		// DeadlineExceeded. (Same convention as buildprogress.go:135,173.)
		if errors.Is(bootstrapCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("bootstrapping builder %q timed out after %s (is the Docker daemon healthy?); output so far:\n%s",
				builderName, OCIBuilderBootstrapTimeout, buf.String())
		}
		return fmt.Errorf("bootstrapping builder %q: %s: %w", builderName, buf.String(), err)
	}
	return nil
}

// buildkitRegistryConfig generates a buildkitd.toml snippet for the given
// registry address. IPv6 addresses must be passed through the hostname alias
// (e.g. "wendy-registry:5000") rather than in bracket notation, because the
// go-toml v1 parser used by buildkitd rejects ']' in table-header keys.
func buildkitRegistryConfig(registryAddr string, plainHTTP bool, keypair *[2]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[registry.\"%s\"]\n", registryAddr)
	if plainHTTP {
		sb.WriteString("  http = true\n")
	}
	sb.WriteString("  insecure = true\n")
	if keypair != nil {
		fmt.Fprintf(&sb, "  [[registry.\"%s\".keypair]]\n", registryAddr)
		fmt.Fprintf(&sb, "    key = %q\n", keypair[0])
		fmt.Fprintf(&sb, "    cert = %q\n", keypair[1])
	}
	return sb.String()
}

// EnsureRegistryBuilderInstance creates builderName only when it does not
// already exist. Registry configuration changes are deliberately not handled
// here: callers update the existing container in place so its BuildKit state
// volume survives dynamic proxy-port and certificate changes.
func EnsureRegistryBuilderInstance(ctx context.Context, builderName string) (created bool, err error) {
	if buildprocess.Run(ctx, ImageBuilderCommandContext(ctx, "docker", "buildx", "inspect", builderName)) == nil {
		return false, nil
	}
	cmd := ImageBuilderCommandContext(ctx, "docker", "buildx", "create",
		"--name", builderName,
		"--driver", "docker-container",
		"--driver-opt", "network=host",
	)
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		if missing := buildxMissingError(ctx); missing != nil {
			return false, missing
		}
		return false, fmt.Errorf("creating buildx builder %q: %s: %w", builderName, string(out), err)
	}
	return true, nil
}

// buildxMissingError explains a failed buildx command whose cause is that
// Docker has no Buildx plugin, and returns nil for any other cause. It runs
// only after a buildx command failed, so a working install never pays for it.
func buildxMissingError(ctx context.Context) error {
	if buildprocess.Run(ctx, ImageBuilderCommandContext(ctx, "docker", "buildx", "version")) == nil {
		return nil
	}
	return BuildxNotInstalledError()
}

// BuildxNotInstalledError is the refusal for a Docker install without the
// Buildx plugin, shared by the pre-build check and buildxMissingError.
func BuildxNotInstalledError() error {
	return failure.WithNextSteps(failuref(buildpreflight.ErrBuilderUnavailable, "%w; wendy builds images with it", buildpreflight.ErrBuildxMissing),
		"Install the Docker Buildx plugin: https://docs.docker.com/go/buildx/ (Docker Desktop, OrbStack and Rancher Desktop include it).",
		"Check it with `docker buildx version`, then run again.")
}

// EnsurePlaintextBuilder ensures the "wendy" buildx builder exists with plain
// HTTP registry config. The config is injected into the builder container via
// docker cp (not --buildkitd-config) to avoid the host-side TOML parser which
// cannot handle IPv6 brackets in registry addresses.
func EnsurePlaintextBuilder(ctx context.Context, configDir, registryAddr string, w io.Writer) (string, error) {
	builderName := os.Getenv("WENDY_BUILDX_BUILDER")
	if builderName == "" {
		builderName = "wendy"
	}

	appliedPath := filepath.Join(configDir, builderName+".applied")

	fullConfig := buildkitRegistryConfig(registryAddr, true, nil)

	appliedConfig, _ := os.ReadFile(appliedPath)
	configChanged := string(appliedConfig) != fullConfig

	created, err := EnsureRegistryBuilderInstance(ctx, builderName)
	if err != nil {
		return "", err
	}
	if created {
		configChanged = true // always inject config into a newly created builder
	}

	// Inject the real config into the existing builder container and restart only
	// when needed. In particular, do not remove/recreate the builder when the
	// per-run registry proxy port changes: its /var/lib/buildkit state is held in
	// a Docker volume, and an in-place restart preserves warm image snapshots.
	// Also re-inject if the container was destroyed (e.g. after colima restart) or
	// was bootstrapped without config injection (default buildkitd.toml lacks http=true).
	containerName := "buildx_buildkit_" + builderName + "0"

	// Read the config currently applied inside the running container (if any).
	var liveContainerConfig string
	if out, err := buildprocess.Output(ctx, exec.CommandContext(ctx, "docker", "exec", containerName,
		"cat", "/etc/buildkit/buildkitd.toml")); err == nil {
		liveContainerConfig = string(out)
	}

	if configChanged || liveContainerConfig != fullConfig {
		if err := updateBuilderConfig(ctx, builderName, fullConfig, w); err != nil {
			return "", fmt.Errorf("updating builder config: %w", err)
		}
		_ = os.WriteFile(appliedPath, []byte(fullConfig), 0o644)
	} else {
		// Builder exists with correct config — just ensure it's running.
		bootstrapCmd := exec.CommandContext(ctx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
		if out, err := buildprocess.CombinedOutput(ctx, bootstrapCmd); err != nil {
			return "", fmt.Errorf("bootstrapping builder: %s: %w", string(out), err)
		}
	}

	return builderName, nil
}

// EnsureMTLSBuilder ensures the "wendy-mtls" buildx builder exists with mTLS
// client certs for the device registry.
func (builderHost *Builder) EnsureMTLSBuilder(ctx context.Context, configDir, registryAddr, containerCertDir string, w io.Writer) (string, error) {
	base := os.Getenv("WENDY_BUILDX_BUILDER")
	if base == "" {
		base = "wendy"
	}
	builderName := base + "-mtls"

	appliedPath := filepath.Join(configDir, base+"-mtls.applied")

	certInfo := builderHost.Certificate()
	if certInfo == nil || certInfo.PemCertificate == "" || !certInfo.HasPrivateKey() {
		return "", failuref(ErrRegistryAuth, "mTLS connection but no CLI certificates available")
	}

	// Write cert files to host; they'll be docker-cp'd into the builder container.
	hostCertDir := filepath.Join(configDir, "certs")
	if err := os.MkdirAll(hostCertDir, 0o700); err != nil {
		return "", fmt.Errorf("creating cert directory: %w", err)
	}

	certPath := filepath.Join(hostCertDir, "client-cert.pem")
	keyPath := filepath.Join(hostCertDir, "client-key.pem")
	caPath := filepath.Join(hostCertDir, "ca.pem")

	keyPEM, err := certInfo.PrivateKeyPEM()
	if err != nil {
		return "", fmt.Errorf("loading client key: %w", err)
	}
	// Preserve the issuer chain, using the same normalization and root omission
	// as the CLI's TLS connections. Cloud v2 peers need the intermediate to
	// verify the operator identity against their trusted root.
	clientCert, err := certs.TLSKeyPair(certInfo.PemCertificate, certInfo.PemCertificateChain, keyPEM)
	if err != nil {
		return "", fmt.Errorf("loading client certificate: %w", err)
	}
	var clientCertPEM []byte
	for _, der := range clientCert.Certificate {
		clientCertPEM = append(clientCertPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	if err := os.WriteFile(certPath, clientCertPEM, 0o644); err != nil {
		return "", fmt.Errorf("writing client cert: %w", err)
	}
	if err := os.WriteFile(keyPath, []byte(keyPEM), 0o600); err != nil {
		return "", fmt.Errorf("writing client key: %w", err)
	}
	if certInfo.PemCertificateChain != "" {
		if err := os.WriteFile(caPath, []byte(certInfo.PemCertificateChain), 0o644); err != nil {
			return "", fmt.Errorf("writing CA cert: %w", err)
		}
	}

	keypair := &[2]string{containerCertDir + "/client-key.pem", containerCertDir + "/client-cert.pem"}
	fullConfig := buildkitRegistryConfig(registryAddr, false, keypair)

	// appliedState uses the buildkitd config plus a SHA-256 digest of the
	// public certificate chain. The certificates are public material; no private
	// key material or derivative is persisted (SOC2-C1, NIST-SC-28, ISO27001-A.8).
	// When the cert changes (rotation, new device), the digest changes and the
	// builder is reconfigured and restarted in place.
	certDigest := sha256.Sum256(clientCertPEM)
	appliedState := fullConfig +
		"\n---CERTHASH---\n" + hex.EncodeToString(certDigest[:])

	appliedConfig, _ := os.ReadFile(appliedPath)
	configChanged := string(appliedConfig) != appliedState

	created, err := EnsureRegistryBuilderInstance(ctx, builderName)
	if err != nil {
		return "", err
	}
	if created {
		configChanged = true // always inject certs and config into a newly created builder
	}

	// Only copy certs and restart the builder when something actually changed.
	// Reconfigure an existing builder in place so its /var/lib/buildkit volume —
	// and therefore its warm image snapshots — survives per-run proxy-port changes.
	// Restarting while another parallel build uses the same builder kills that build.
	if configChanged {
		if err := copyCertsToBuilder(ctx, builderName, hostCertDir, containerCertDir); err != nil {
			return "", fmt.Errorf("copying certs to builder: %w", err)
		}
		if err := updateBuilderConfig(ctx, builderName, fullConfig, w); err != nil {
			return "", fmt.Errorf("updating builder config: %w", err)
		}
		_ = os.WriteFile(appliedPath, []byte(appliedState), 0o600)
	} else {
		// Builder exists with correct config — just ensure it's running.
		bootstrapCmd := exec.CommandContext(ctx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
		if out, err := buildprocess.CombinedOutput(ctx, bootstrapCmd); err != nil {
			return "", fmt.Errorf("bootstrapping builder: %s: %w", string(out), err)
		}
	}

	return builderName, nil
}

// copyCertsToBuilder bootstraps the buildx builder container and copies TLS
// client certificates from the host into it so buildkitd can authenticate
// with the device registry.
func copyCertsToBuilder(ctx context.Context, builderName, hostCertDir, containerCertDir string) error {
	// Bootstrap the builder to ensure the container is running.
	cmd := exec.CommandContext(ctx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		return fmt.Errorf("bootstrapping builder: %s: %w", string(out), err)
	}

	// The docker-container driver names the container buildx_buildkit_<name>0.
	containerName := "buildx_buildkit_" + builderName + "0"

	// Copy cert files into the running container.
	cmd = exec.CommandContext(ctx, "docker", "cp", hostCertDir+"/.", containerName+":"+containerCertDir)
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		return fmt.Errorf("docker cp certs: %s: %w", string(out), err)
	}

	return nil
}

// updateBuilderConfig bootstraps the buildx builder container (if not already
// running), writes a new buildkitd.toml into it, and restarts so the updated
// configuration takes effect.
func updateBuilderConfig(ctx context.Context, builderName, config string, w io.Writer) error {
	fmt.Fprintf(w, "[buildx] bootstrapping builder %q\n", builderName)
	bootstrapCmd := exec.CommandContext(ctx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
	if out, err := buildprocess.CombinedOutput(ctx, bootstrapCmd); err != nil {
		return fmt.Errorf("bootstrapping builder: %s: %w", string(out), err)
	}
	fmt.Fprintf(w, "[buildx] bootstrap done\n")

	containerName := "buildx_buildkit_" + builderName + "0"
	const containerConfigPath = "/etc/buildkit/buildkitd.toml"

	// Write config to a temp file, then docker-cp it in.
	tmp, err := os.CreateTemp("", "buildkitd-*.toml")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.WriteString(config); err != nil {
		tmp.Close()
		return fmt.Errorf("writing temp config: %w", err)
	}
	tmp.Close()

	fmt.Fprintf(w, "[buildx] copying config into container %q\n", containerName)
	cmd := exec.CommandContext(ctx, "docker", "cp", tmp.Name(), containerName+":"+containerConfigPath)
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		return fmt.Errorf("docker cp config: %s: %w", string(out), err)
	}

	// Inject a clean Docker config without credsStore so buildkitd (running on
	// Linux inside Colima) does not call docker-credential-osxkeychain, which
	// is a macOS binary that does not exist on Linux and causes "signal: killed"
	// errors when pulling public base images (e.g. python:3.11-slim).
	fmt.Fprintf(w, "[buildx] injecting clean docker config into container %q\n", containerName)
	injectCmd := exec.CommandContext(ctx, "docker", "exec", containerName,
		"sh", "-c", `mkdir -p /root/.docker && printf '{"auths":{}}' > /root/.docker/config.json`)
	if out, err := buildprocess.CombinedOutput(ctx, injectCmd); err != nil {
		// Non-fatal: log the error but proceed. The credential helper may still
		// fail for private images, but public images will work without credentials.
		fmt.Fprintf(w, "[buildx] warning: could not inject docker config: %s\n", string(out))
	} else {
		fmt.Fprintf(w, "[buildx] docker config injected\n")
	}

	fmt.Fprintf(w, "[buildx] restarting container %q\n", containerName)
	cmd = exec.CommandContext(ctx, "docker", "restart", containerName)
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		return fmt.Errorf("restarting builder: %s: %w", string(out), err)
	}
	fmt.Fprintf(w, "[buildx] container restarted, waiting for buildkitd\n")

	bootstrapAfterRestart := exec.CommandContext(ctx, "docker", "buildx", "inspect", "--bootstrap", "--builder", builderName)
	if out, err := buildprocess.CombinedOutput(ctx, bootstrapAfterRestart); err != nil {
		return fmt.Errorf("waiting for builder after restart: %s: %w", string(out), err)
	}
	fmt.Fprintf(w, "[buildx] builder ready\n")

	return nil
}

// BuildxLocalCacheDir returns the local buildx cache directory
// (--cache-to/--cache-from type=local) for a build. A non-empty cacheKey gives
// the build its own isolated subdir so concurrent multi-service builds never
// share one cache dir — BuildKit's local cache-export ingest store is not safe
// for concurrent writers and parallel builds clobber each other's temp files
// (WDY-1689). An empty cacheKey uses the shared base dir so single and
// sequential builds keep their cross-run cache. Used by the registry-push build
// path; the OCI-export path embeds its cache inline in the layout instead.
func BuildxLocalCacheDir(userCache, cacheKey string) string {
	dir := filepath.Join(userCache, "wendy", "buildx")
	if cacheKey != "" {
		dir = filepath.Join(dir, buildxCacheSubdir(cacheKey))
	}
	return dir
}

// buildxCacheSubdirNameLimit caps the readable part of a cache subdir name so
// long service names cannot push the full cache path past filesystem limits.
const buildxCacheSubdirNameLimit = 48

// buildxCacheSubdir maps a build's cache key to one filesystem-safe path element
// that is unique per key. The readable prefix keeps the cache browsable
// (…/buildx/ros2multi-talker-<sha256>) while the full digest suffix makes
// collisions computationally infeasible: sanitization alone folds distinct
// service names together ("a/b" and "a-b", "Talker" and "talker"), and a
// collision silently restores the concurrent-ingest corruption this isolation
// exists to prevent (WDY-1711). The suffix also keeps the element from ever
// being "." or ".." — service names are not schema-constrained, and a bare ".."
// would place the cache outside its root.
func buildxCacheSubdir(cacheKey string) string {
	sum := sha256.Sum256([]byte(cacheKey))
	name := SanitizeAppleContainerTag(cacheKey)
	if len(name) > buildxCacheSubdirNameLimit {
		name = name[:buildxCacheSubdirNameLimit]
	}
	return name + "-" + hex.EncodeToString(sum[:])
}

// CleanDockerConfigContents is the credential-helper-free Docker config the
// build paths point DOCKER_CONFIG at.
const CleanDockerConfigContents = `{"auths":{}}`

// cleanDockerConfigLinkSeq names ensureCleanDockerConfig's temporary links, so
// concurrent builds in one process never pick the same name.
var cleanDockerConfigLinkSeq atomic.Uint64

// EnsureCleanDockerConfig materializes a Docker config directory without a
// credsStore credential helper and returns its path. It returns "" on Windows,
// where the host's own config is used unchanged.
//
// On macOS the default config has "credsStore":"osxkeychain". When docker buildx
// forwards credentials to buildkitd via the build session, it calls the
// credential helper on the host. In CI (launchd agent context), the Keychain is
// inaccessible and the helper is killed → "signal: killed". Public images (e.g.
// python:3.11-slim) need no credentials; anonymous pull works fine with an empty
// auths map.
//
// On Windows, Docker Desktop's credential helper is always available and
// symlinks for builder-state lookup are unreliable in elevated processes, so we
// skip this override entirely and let docker use its normal config.
//
// The config file is written atomically (temp file + rename) and only when its
// contents differ. Concurrent service builds (the multibuild parallel path) all
// call this while other builds' buildx clients are reading the very same file,
// and a plain truncate-then-write briefly exposes an empty config to those
// readers — one more piece of shared build state that must be concurrency-safe
// (WDY-1711).
func EnsureCleanDockerConfig() (string, error) {
	if runtime.GOOS == "windows" {
		return "", nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home directory: %w", err)
	}
	dir := filepath.Join(home, ".cache", "wendy", "docker-config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating clean docker config directory: %w", err)
	}

	configFile := filepath.Join(dir, "config.json")
	if existing, err := os.ReadFile(configFile); err != nil || string(existing) != CleanDockerConfigContents {
		tmp, err := os.CreateTemp(dir, "config.json.*")
		if err != nil {
			return "", fmt.Errorf("writing clean docker config: %w", err)
		}
		tmpName := tmp.Name()
		_, writeErr := tmp.WriteString(CleanDockerConfigContents)
		if closeErr := tmp.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr == nil {
			writeErr = os.Chmod(tmpName, 0o644)
		}
		if writeErr == nil {
			writeErr = os.Rename(tmpName, configFile)
		}
		if writeErr != nil {
			os.Remove(tmpName)
			return "", fmt.Errorf("writing clean docker config: %w", writeErr)
		}
	}

	// Symlink subdirs that docker/buildx need to find plugins and builder state.
	origDockerConfig := os.Getenv("DOCKER_CONFIG")
	if origDockerConfig == "" {
		origDockerConfig = filepath.Join(home, ".docker")
	}
	for _, subdir := range []string{"buildx", "cli-plugins", "contexts"} {
		src := filepath.Join(origDockerConfig, subdir)
		dst := filepath.Join(dir, subdir)
		// Create the source as docker itself would on first use. A link to a
		// missing directory is worse than no link: buildx's first write through
		// it fails with "mkdir …/buildx: file exists" (an account with no
		// ~/.docker yet, such as root on a device). Creating it also repairs a
		// link an earlier run left dangling. Best-effort, like the links.
		_ = os.MkdirAll(src, 0o700)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if _, err := os.Stat(src); err != nil {
			// src could not be created: drop a dangling link so docker can
			// make a real directory. Only a link is removed, never what a
			// concurrent build's buildx made here.
			if info, err := os.Lstat(dst); err == nil && info.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(dst)
			}
			continue
		}
		// dst is missing or a dangling link. Make the link at a temporary name
		// and rename it over dst: the rename swaps a dangling link atomically
		// and fails on a directory, so a good link that a concurrent build
		// just made is never removed, and buildx can't create a real
		// directory in a gap between a remove and a symlink.
		tmp := fmt.Sprintf("%s.link-%d-%d", dst, os.Getpid(), cleanDockerConfigLinkSeq.Add(1))
		if err := os.Symlink(src, tmp); err == nil {
			if err := os.Rename(tmp, dst); err != nil {
				_ = os.Remove(tmp)
			}
		}
	}

	return dir, nil
}

// DockerConfigEnv returns the build command's environment with DOCKER_CONFIG
// pointed at configDir, or nil when configDir is empty (Windows) and the
// process environment should be inherited unchanged.
func DockerConfigEnv(configDir string) []string {
	if configDir == "" {
		return nil
	}
	baseEnv := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "DOCKER_CONFIG=") {
			baseEnv = append(baseEnv, e)
		}
	}
	// The credential-free config intentionally omits the user's config.json.
	// Carry its active context explicitly, otherwise buildx silently switches
	// back to default while docker version/inspect used the selected daemon.
	if context, _ := DockerSelection(); context != "" && os.Getenv("DOCKER_CONTEXT") == "" {
		baseEnv = append(baseEnv, "DOCKER_CONTEXT="+context)
	}
	return append(baseEnv, "DOCKER_CONFIG="+configDir)
}

// dialErr, when non-nil, exposes the registry proxy's most recent failure to
// reach the device registry; a refused dial short-circuits the retry loop.
func (builderHost *Builder) BuildAndPushImage(ctx context.Context, dir, registryAddr, registryImage, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer, useMTLS bool, dialErr func() error) error {
	// Serialize against other wendy processes: the buildx builder is shared, and
	// reconfiguring or restarting it mid-build kills a concurrent build (#1017).
	// Concurrent builds within this process share the lock via reference counting.
	releaseLock, err := BuildLock.Acquire(ctx, logOutput)
	if err != nil {
		return err
	}
	defer releaseLock()

	builder, effectiveAddr, err := builderHost.ensureBuildxBuilder(ctx, registryAddr, useMTLS, logOutput)
	if err != nil {
		return classify(buildpreflight.ErrBuilderUnavailable, err)
	}

	// When an IPv6 alias is in use, rewrite the image reference to match.
	if effectiveAddr != registryAddr {
		registryImage = strings.Replace(registryImage, registryAddr, effectiveAddr, 1)
	}

	// Use UserCacheDir so the cache lives in the platform's idiomatic location:
	// %LOCALAPPDATA% on Windows, ~/Library/Caches on macOS, $XDG_CACHE_HOME (or
	// ~/.cache) on Linux.
	userCache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("finding user cache directory: %w", err)
	}
	cacheDir := BuildxLocalCacheDir(userCache, cacheKey)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return fmt.Errorf("creating cache directory: %w", err)
	}

	cleanDockerConfigDir, err := EnsureCleanDockerConfig()
	if err != nil {
		return err
	}

	// buildkitd inside the Linux VM appends "/index.json" to the cache src/dest,
	// so pass forward-slash paths to avoid mixed-separator warnings on Windows.
	cacheDirSlash := filepath.ToSlash(cacheDir)
	args := []string{
		"buildx", "build",
		"--builder", builder,
		"--platform", platform,
		"--progress", BuildxProgressMode(ctx),
	}
	if dockerfile != "" {
		// Callers validate the filename at their own boundary: the CLI flag path
		// uses the strict validateDockerfileName, and Compose uses the broader
		// projectinput.ValidateComposeDockerfileName so names like "Containerfile" and
		// "web.Dockerfile" pass through. confinedDockerfilePath enforces
		// containment and regular-file checks and yields an absolute path, which
		// docker buildx -f cannot misinterpret as a flag.
		resolvedDockerfile, err := builderHost.ConfinedDockerfilePath(dir, dockerfile)
		if err != nil {
			return err
		}
		args = append(args, "-f", resolvedDockerfile)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "index.json")); err == nil {
		args = append(args, "--cache-from", "type=local,src="+cacheDirSlash)
	}
	args = append(args, "--cache-to", "type=local,dest="+cacheDirSlash)
	// Sort keys so the argument order is stable across runs, which keeps
	// build logs reproducible and avoids flakiness in tests that assert args.
	keys, err := SortedValidatedBuildArgKeys(buildArgs)
	if err != nil {
		return err
	}
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	args = append(args,
		"--output", "type=image,name="+registryImage+",push=true",
		".",
	)

	// Build the command environment once; it is reused across retry attempts.
	// On macOS/Linux, override DOCKER_CONFIG so the buildx client does not
	// call the host credential helper when setting up the build session.
	// On Windows we leave DOCKER_CONFIG untouched (cleanDockerConfigDir == "").
	cmdEnv := DockerConfigEnv(cleanDockerConfigDir)

	fmt.Fprintf(logOutput, "[buildx] starting build: docker %s\n", strings.Join(RedactBuildArgsForLog(args), " "))

	// Build and push, retrying transient registry/push failures. Images push to
	// the device registry through one shared mTLS tunnel; under concurrent
	// multi-service load it can briefly collapse (TLS handshake timeouts on even
	// cheap blob HEADs) and buildkit reports the whole build as failed though the
	// device is healthy (WDY-1690). A retry is cheap: the build is a cache hit and
	// buildkit re-pushes only the blobs that did not make it.
	var lastErr error
	for attempt := 1; attempt <= MaxBuildPushAttempts; attempt++ {
		capture := &capturingWriter{w: streamOutput}
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Dir = dir
		cmd.Stdout = capture
		cmd.Stderr = capture
		if cmdEnv != nil {
			cmd.Env = cmdEnv
		}

		err := buildprocess.Run(ctx, cmd)
		if err == nil {
			return nil
		}
		lastErr = err
		var lastDial error
		if dialErr != nil {
			lastDial = dialErr()
		}
		if !ShouldRetryPush(ctx.Err(), attempt, capture.String(), lastDial) {
			if IsDialRefused(lastDial) {
				fmt.Fprintf(logOutput, "[buildx] device registry refused the connection; not retrying\n")
			}
			break
		}
		backoff := buildPushRetryBackoff(attempt)
		fmt.Fprintf(logOutput, "[buildx] transient registry/push error; retrying in %s (attempt %d/%d)\n", backoff, attempt+1, MaxBuildPushAttempts)
		select {
		case <-ctx.Done():
			return failuref(ErrBuildFailed, "docker buildx build failed: %w", lastErr)
		case <-time.After(backoff):
		}
	}
	return failuref(ErrBuildFailed, "docker buildx build failed: %w", lastErr)
}

// MaxBuildPushAttempts bounds how many times a fused buildx build+push is retried
// on a transient registry/push failure (WDY-1690).
const MaxBuildPushAttempts = 3

// ShouldRetryPush decides whether a failed buildx build+push attempt is worth
// retrying. Cancellation, the final attempt, and non-transient output never
// retry; neither does a registry that actively refused the proxy's dial —
// nothing is listening there, so every retry would fail identically.
func ShouldRetryPush(ctxErr error, attempt int, output string, dialErr error) bool {
	if ctxErr != nil || attempt >= MaxBuildPushAttempts {
		return false
	}
	if IsDialRefused(dialErr) {
		return false
	}
	return IsTransientPushError(output)
}

// buildPushRetryBackoff returns the wait before retry N+1 (2s, 4s). The tunnel
// recovers quickly once concurrent push pressure drops, so a short linear backoff
// is enough.
func buildPushRetryBackoff(attempt int) time.Duration {
	return time.Duration(attempt) * 2 * time.Second
}

// transientPushErrorRe matches buildkit output for registry/push failures that
// are worth retrying — the device-registry tunnel collapsing under concurrent
// pushes surfaces as TLS handshake timeouts and push failures, not as a genuine
// build error (WDY-1690).
var transientPushErrorRe = regexp.MustCompile(`(?i)(tls handshake timeout|failed to push|failed to do request|connection reset by peer|i/o timeout|unexpected eof|broken pipe|write: connection timed out|503 service unavailable|429 too many requests)`)

func IsTransientPushError(output string) bool {
	return transientPushErrorRe.MatchString(output)
}

// capturingWriter tees writes to an underlying writer while retaining the last
// maxCaptureBytes bytes, so a failed build's tail can be classified for the
// push-retry path (WDY-1690) without buffering the entire (large) build log.
type capturingWriter struct {
	w   io.Writer
	buf []byte
}

const maxCaptureBytes = 64 << 10

func (c *capturingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.buf = append(c.buf, p[:n]...)
	if len(c.buf) > maxCaptureBytes {
		c.buf = append([]byte(nil), c.buf[len(c.buf)-maxCaptureBytes:]...)
	}
	return n, err
}

func (c *capturingWriter) String() string { return string(c.buf) }

func (builderHost *Builder) BuildAndPushImageWithBuilder(ctx context.Context, builder, dir, registryAddr, registryImage, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer, useMTLS bool, dialErr func() error) error {
	normalized, err := builderHost.Normalize(builder)
	if err != nil {
		return err
	}
	switch normalized {
	case ImageBuilderDocker:
		return builderHost.BuildAndPushImage(ctx, dir, registryAddr, registryImage, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput, useMTLS, dialErr)
	case ImageBuilderAppleContainer:
		return builderHost.buildAndPushImageWithAppleContainer(ctx, dir, registryImage, platform, dockerfile, buildArgs, streamOutput, logOutput, useMTLS)
	default:
		return fmt.Errorf("unsupported image builder %q", normalized)
	}
}

func (builderHost *Builder) BuildAndPushImageForAgent(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer) error {
	if _, err := builderHost.Normalize(builder); err != nil {
		return err
	}
	if ImageBuilderWasExplicit(builder) {
		return builderHost.buildAndPushImageForAgentWithBuilder(ctx, conn, regPort, agentOS, builder, dir, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput)
	}
	// An opt-in direct LLB Stagefile must reach BuildKit even on Apple silicon;
	// the ordinary automatic Apple Container attempt only understands the
	// generated Dockerfile and would silently exercise the wrong backend.
	_, directLLB, err := builderHost.DirectStagefileLLBPlan(ctx, dir, dockerfile, ImageBuilderDocker)
	if err != nil {
		return err
	}
	if !directLLB && ShouldAutoAttemptAppleContainerBuilder() {
		// Apple Container builds don't use buildx, so the local-cache key never
		// applies; only the Docker fallback below consumes it. The auto-attempt path
		// must not prompt or start services as a side effect: if Apple Container is
		// not already ready, fall back to Docker. Use --builder apple-container to
		// require Apple Container and get the startup prompt.
		if err := builderHost.CheckApple(ctx); err != nil {
			LogAppleContainerFallback(logOutput, err)
		} else if err := builderHost.buildAndPushImageForAgentWithBuilder(ctx, conn, regPort, agentOS, ImageBuilderAppleContainer, dir, repo, platform, dockerfile, buildArgs, "", streamOutput, logOutput); err == nil {
			return nil
		} else if IsRegistryUnavailable(err) {
			// The device registry refuses connections; the Docker fallback pushes
			// to the same registry and would fail identically — surface the
			// actionable error instead of burning a full rebuild.
			return err
		} else {
			LogAppleContainerFallback(logOutput, err)
		}
	}
	return builderHost.buildAndPushImageForAgentWithBuilder(ctx, conn, regPort, agentOS, ImageBuilderDocker, dir, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput)
}

func (builderHost *Builder) buildAndPushImageForAgentWithBuilder(ctx context.Context, conn *grpcclient.AgentConnection, regPort int, agentOS, builder, dir, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer) error {
	normalized, err := builderHost.Normalize(builder)
	if err != nil {
		return err
	}

	// Docker deployments build through the stable OCI-export builder and push
	// from the host. BuildKit therefore never receives a deployment's temporary
	// registry address, so one `wendy run` cannot reconfigure/restart the shared
	// builder underneath another. Independent app/service layouts and local
	// caches are keyed separately and may build concurrently; the same key is
	// serialized by lockOCILayoutDir.
	if normalized == ImageBuilderDocker {
		registryAddr, useMTLS, cleanup, dialErr, resolveErr := builderHost.ResolveRegistryForSwiftAgent(ctx, conn, regPort)
		if resolveErr != nil {
			return resolveErr
		}
		defer cleanup()

		if err := builderHost.buildAndPushImageViaOCILayout(ctx, dir, registryAddr, repo, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput, useMTLS); err != nil {
			return MaybeRegistryUnavailable(agentOS, conn.Host, dialErr, err)
		}
		return nil
	}

	registryAddr, cleanup, useMTLS, dialErr, err := builderHost.resolveRegistryForImageBuilder(ctx, conn, regPort, normalized)
	if err != nil {
		return err
	}
	defer cleanup()

	registryImage := fmt.Sprintf("%s/%s:latest", registryAddr, strings.ToLower(repo))
	if err := builderHost.BuildAndPushImageWithBuilder(ctx, normalized, dir, registryAddr, registryImage, platform, dockerfile, buildArgs, cacheKey, streamOutput, logOutput, useMTLS, dialErr); err != nil {
		return MaybeRegistryUnavailable(agentOS, conn.Host, dialErr, err)
	}
	return nil
}

// QuietBuildLogKey marks a context whose build routed logOutput into a
// failure-only buffer instead of a live-rendered destination. Compose and
// multi-service builds do this for two unrelated reasons — an explicit quiet
// build (wendy watch's non-verbose mode), or an interactive per-service
// spinner that doesn't render logOutput at all (see ociLayoutBuildWaitNotice)
// — and buildProgressInteractive() alone can only see the second one. The
// callers that know which applies (buildComposeServicesParallel,
// buildServicesParallelWithContent) tag ctx with it; everything downstream —
// buildAndPrepareComposeImage AND buildAndPushImageViaOCILayout, since
// --chunking=off routes Compose/multi-service through the latter too — reads
// it back via ctx rather than needing a new parameter threaded through every
// function in between (and through every test fake of buildComposeServiceImage/
// buildServiceImage, which share those functions' signature).
type QuietBuildLogKey struct{}

func quietBuildLogFromContext(ctx context.Context) bool {
	quiet, _ := ctx.Value(QuietBuildLogKey{}).(bool)
	return quiet
}

// OCILayoutBuildWaitNotice returns the onWait callback for a layout lock taken
// during a build. Interactive single-app builds render logOutput's lines live
// as the synthetic "preparing buildx builder" step (newBuildSetupStepWriter),
// so the notice belongs there, same as any other setup-log line. Everything
// else goes straight to stderr instead: non-interactive builds only flush
// logOutput through the 15s plain-progress heartbeat
// (tui.PlainHeartbeatInterval), and a quiet build's logOutput (see
// quietBuildLogKey) is a failure-only buffer regardless of interactivity —
// unlike plain non-interactivity, buildProgressInteractive() can't see that
// on its own, hence reading it from ctx.
//
// Interactive Compose/multi-service builds that are NOT quiet still route
// logOutput into their own failure-only buffer (compose.go/multibuild.go's
// per-service &logBuf), not the live per-service detail line — no existing
// mechanism threads logOutput into that line, and adding one is out of scope
// here, so that specific case is a known, accepted gap: the notice is
// silently lost unless the build later fails.
func (builderHost *Builder) OCILayoutBuildWaitNotice(ctx context.Context, repo string, logOutput io.Writer) func() {
	return func() {
		if !quietBuildLogFromContext(ctx) && builderHost.Interactive() {
			fmt.Fprintf(logOutput, "Waiting for another wendy run of %s to release the build cache…\n", repo)
			return
		}
		builderHost.Notice("Waiting for another wendy run of %s to release the build cache…", repo)
	}
}

// buildAndPushImageViaOCILayout is the concurrency-safe Docker deployment
// path. A stable, registry-agnostic BuildKit builder writes a persistent OCI
// layout; the host then pushes that image to the device. Per-app/service locks
// protect the lazy OCI files while allowing unrelated deployments to overlap.
func (builderHost *Builder) buildAndPushImageViaOCILayout(ctx context.Context, dir, registryAddr, repo, platform, dockerfile string, buildArgs map[string]string, cacheKey string, streamOutput, logOutput io.Writer, useMTLS bool) error {
	userCache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("finding user cache directory: %w", err)
	}

	repo = strings.ToLower(repo)
	layoutDir := ChunkLayoutDir(userCache, repo, platform)
	releaseLayout, err := LockOCILayoutDirNotify(ctx, layoutDir, builderHost.OCILayoutBuildWaitNotice(ctx, repo, logOutput))
	if err != nil {
		return err
	}
	defer releaseLayout()
	defer func() { _ = GcOCILayoutDir(layoutDir) }()

	native, err := builderHost.BuildOrUpdateOCILayout(dir, dockerfile, platform, ResolvedStagefileBackend(ctx), buildArgs, layoutDir, func() error {
		return builderHost.BuildImageToOCILayoutDirWithDocker(ctx, dir, dockerfile, platform, buildArgs, layoutDir, streamOutput, logOutput)
	})
	if err != nil {
		return err
	}
	if native {
		fmt.Fprintln(logOutput, "[stagefile] app layer(s) resolved natively; buildx and cache export skipped")
	}

	fmt.Fprintf(logOutput, "[registry] pushing OCI image to %s/%s:latest\n", registryAddr, repo)
	if err := builderHost.PushOCILayoutToRegistry(ctx, layoutDir, platform, registryAddr, repo, useMTLS); err != nil {
		return err
	}
	return nil
}

func (builderHost *Builder) buildAndPushImageWithAppleContainer(ctx context.Context, dir, registryImage, platform, dockerfile string, buildArgs map[string]string, streamOutput, logOutput io.Writer, useMTLS bool) error {
	if useMTLS {
		return failuref(ErrRegistryAuth, "Apple Container builder cannot push directly to an mTLS registry; use --builder docker or connect through a local registry proxy")
	}
	if err := builderHost.CheckApple(ctx); err != nil {
		return err
	}
	if err := builderHost.BuildImageWithAppleContainer(ctx, dir, registryImage, platform, dockerfile, buildArgs, streamOutput, logOutput); err != nil {
		return err
	}

	scheme, err := AppleContainerPushScheme(registryImage)
	if err != nil {
		return err
	}
	args := []string{"image", "push", "--scheme", scheme, "--platform", platform, registryImage}
	fmt.Fprintf(logOutput, "[apple-container] pushing image: container %s\n", strings.Join(args, " "))
	cmd := ImageBuilderCommandContext(ctx, "container", args...)
	cmd.Stdout = streamOutput
	cmd.Stderr = streamOutput
	if err := buildprocess.Run(ctx, cmd); err != nil {
		return failuref(ErrTransferFailed, "container image push failed: %w", err)
	}
	return nil
}

func (builderHost *Builder) BuildImageWithAppleContainer(ctx context.Context, dir, imageName, platform, dockerfile string, buildArgs map[string]string, streamOutput, logOutput io.Writer) error {
	buildContext, err := AppleContainerBuildContextPath(dir)
	if err != nil {
		return fmt.Errorf("resolving project path: %w", err)
	}
	contextMonitor := newAppleContainerBuildContextMonitor(buildContext)
	streamOutput = contextMonitor.wrapStream(streamOutput)
	// --progress plain emits the deterministic BuildKit log format (#N, DONE Ns,
	// [stage N/M]) that the shared build parser understands; the default
	// (--progress auto) renders an interactive [+] Building UI the parser cannot
	// read, so the renderer would show nothing.
	args := []string{"build", "--progress", "plain", "--platform", platform, "-t", imageName}
	if dockerfile != "" {
		resolvedDockerfile, err := builderHost.AppleContainerBuildFilePath(dir, dockerfile)
		if err != nil {
			return err
		}
		args = append(args, "-f", resolvedDockerfile)
	}
	keys, err := SortedValidatedBuildArgKeys(buildArgs)
	if err != nil {
		return err
	}
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	args = append(args, buildContext)

	fmt.Fprintf(logOutput, "[apple-container] starting build: container %s\n", strings.Join(RedactBuildArgsForLog(args), " "))
	cmd := ImageBuilderCommandContext(ctx, "container", args...)
	cmd.Dir = buildContext
	cmd.Stdout = streamOutput
	cmd.Stderr = streamOutput
	if err := buildprocess.Run(ctx, cmd); err != nil {
		return failuref(ErrBuildFailed, "container build failed: %w", contextMonitor.wrapBuildError(err))
	}
	return nil
}

func AppleContainerBuildContextPath(projectPath string) (string, error) {
	buildContext, err := filepath.Abs(projectPath)
	if err != nil {
		return "", err
	}
	if ImageBuilderHostGOOS() == "darwin" {
		if normalized, ok := appleContainerTmpAlias(buildContext); ok {
			return normalized, nil
		}
	}
	return buildContext, nil
}

func (builderHost *Builder) AppleContainerBuildFilePath(projectPath, dockerfile string) (string, error) {
	resolved, err := builderHost.ConfinedDockerfilePath(projectPath, dockerfile)
	if err != nil {
		return "", err
	}
	if ImageBuilderHostGOOS() == "darwin" {
		if normalized, ok := appleContainerTmpAlias(resolved); ok {
			return normalized, nil
		}
	}
	return resolved, nil
}

func appleContainerTmpAlias(path string) (string, bool) {
	const privateTmp = "/private/tmp"
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	if canonical != privateTmp && !strings.HasPrefix(canonical, privateTmp+"/") {
		return "", false
	}
	candidate := "/tmp" + strings.TrimPrefix(canonical, privateTmp)
	candidateCanonical, err := filepath.EvalSymlinks(candidate)
	if err != nil || candidateCanonical != canonical {
		return "", false
	}
	return candidate, true
}

func (builderHost *Builder) resolveRegistryForImageBuilder(ctx context.Context, conn *grpcclient.AgentConnection, port int, builder string) (registryAddr string, cleanup func(), useMTLS bool, dialErr func() error, err error) {
	normalized, err := builderHost.Normalize(builder)
	if err != nil {
		return "", nil, false, nil, err
	}
	switch normalized {
	case ImageBuilderDocker:
		registryAddr, cleanup, dialErr, err = builderHost.ResolveRegistryForAgent(ctx, conn, port)
		// A Closed device reached with this computer's key is pushed to
		// through a loopback proxy that holds the key, so BuildKit itself
		// pushes plain HTTP.
		return registryAddr, cleanup, conn.IsMTLS && !conn.IsLocalOperator, dialErr, err
	case ImageBuilderAppleContainer:
		return builderHost.ResolveRegistryForAppleContainer(ctx, conn, port)
	default:
		return "", nil, false, nil, fmt.Errorf("unsupported image builder %q", normalized)
	}
}

// resolveRegistry determines how to reach the device registry from Docker buildx.
// Buildkitd runs inside the Docker VM (Colima/Docker Desktop) and cannot reach
// LAN devices directly — only the macOS host can. We always proxy through
// host.docker.internal so buildkitd can push via the host regardless of whether
// the address is link-local or a routable LAN IP.
//
// The returned cleanup function MUST be called when the build is complete to
// stop the proxy and release the port. dialErr reports the proxy's most recent
// failure to reach the device registry (nil when there is no proxy or the last
// attempt succeeded); it is non-nil on every nil-error return.
func (builderHost *Builder) resolveRegistry(ctx context.Context, host string, port int) (registryAddr string, cleanup func(), dialErr func() error, err error) {
	resolved := builderHost.ResolveRegistryIP(host)

	// On Linux, buildkitd uses host networking (--driver-opt network=host) and
	// can reach LAN devices directly. No proxy needed, and host.docker.internal
	// does not exist on Linux.
	if runtime.GOOS == "linux" {
		addr := resolved
		if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
			addr = "[" + addr + "]"
		}
		return fmt.Sprintf("%s:%d", addr, port), func() {}, func() error { return nil }, nil
	}

	// On macOS, buildkitd runs inside the Colima VM and cannot reach LAN devices
	// directly. Proxy through host.docker.internal so the VM reaches the macOS host,
	// which then forwards to the device.
	//
	// For link-local addresses (USB devices), dial via the original hostname so
	// the host's resolver supplies the zone ID needed for link-local routing.
	// For routable LAN addresses, dial the resolved IP directly.
	var target string
	if IsLinkLocalIP(resolved) {
		target = net.JoinHostPort(host, strconv.Itoa(port))
	} else {
		target = net.JoinHostPort(resolved, strconv.Itoa(port))
	}

	// Bind loopback only; the Docker VM forwards host.docker.internal to it.
	proxy, err := builderHost.StartRegistryProxy(ctx, RegistryProxyListenAddr, target)
	if err != nil {
		return "", nil, nil, fmt.Errorf("starting registry proxy: %w", err)
	}

	registryAddr = fmt.Sprintf("host.docker.internal:%d", proxy.Port())
	return registryAddr, proxy.Close, proxy.LastDialError, nil
}

// ensureBuildxBuilderMu serializes builder creation so that concurrent service
// builds don't race on "docker buildx create --name <builder>": the second
// caller would fail with "existing instance for … but no append mode".
var ensureBuildxBuilderMu sync.Mutex

// registryProxyEntry is the cached result of resolving a device registry for
// one AgentConnection: the stable proxy address plus the proxy's dial-error
// accessor, so every build sharing the proxy can also inspect why pushes
// through it are failing (e.g. a Mac agent with no container runtime).
type registryProxyEntry struct {
	addr    string
	dialErr func() error
	ready   chan struct{} // Closed after connection-lifetime registration completes.
	err     error         // Protected by dockerRegistryProxyCacheMu.
}

func (e *registryProxyEntry) result(ctx context.Context) (string, func(), func() error, error) {
	select {
	case <-e.ready:
	case <-ctx.Done():
		return "", nil, nil, ctx.Err()
	}
	DockerRegistryProxyCacheMu.Lock()
	defer DockerRegistryProxyCacheMu.Unlock()
	if e.err != nil {
		return "", nil, nil, e.err
	}
	return e.addr, func() {}, e.dialErr, nil
}

// DockerRegistryProxyAddrs caches one proxy entry per AgentConnection. The
// proxy is allocated once (port 0 → OS-assigned) and reused for all pushes on
// that connection, so the buildx builder config never changes between concurrent
// builds and no builder teardown races can kill an in-flight push.
var (
	DockerRegistryProxyCacheMu sync.Mutex
	DockerRegistryProxyAddrs   = map[*grpcclient.AgentConnection]*registryProxyEntry{}
)

// ResolveRegistryForAgent determines how Docker buildx should reach the
// agent's registry. The proxy is started once per connection and cached so
// concurrent pushes to the same device share a stable host:port address.
// dialErr reports the shared proxy's most recent failure to reach the device
// registry; it is non-nil on every nil-error return.
func (builderHost *Builder) ResolveRegistryForAgent(ctx context.Context, conn *grpcclient.AgentConnection, port int) (registryAddr string, cleanup func(), dialErr func() error, err error) {
	port, err = builderHost.RegistryHostPortForAgent(ctx, conn, port)
	if err != nil {
		return "", nil, nil, err
	}
	registryDial, err := builderHost.RegistryDialerFor(conn)
	if err != nil {
		return "", nil, nil, err
	}
	// Hold the lock during cache lookup and proxy creation so concurrent callers
	// share one proxy. Proxy creation is just a local
	// net.Listen call, so the lock is held only briefly.
	DockerRegistryProxyCacheMu.Lock()

	if entry, ok := DockerRegistryProxyAddrs[conn]; ok {
		DockerRegistryProxyCacheMu.Unlock()
		return entry.result(ctx)
	}

	// Start a proxy tied to context.Background so it outlives this push and is
	// reused by subsequent pushes on the same connection.
	var addr string
	var stopProxy func()

	if registryDial == nil {
		addr, stopProxy, dialErr, err = builderHost.resolveRegistry(context.Background(), conn.Host, port)
		if err != nil {
			DockerRegistryProxyCacheMu.Unlock()
			return "", nil, nil, err
		}
	} else {
		// Bind loopback only; the Docker VM forwards host.docker.internal to it.
		proxy, proxyErr := StartRegistryProxyWithDialer(context.Background(), RegistryProxyListenAddr, func(ctx context.Context) (net.Conn, error) {
			return registryDial(ctx, port)
		})
		if proxyErr != nil {
			DockerRegistryProxyCacheMu.Unlock()
			return "", nil, nil, fmt.Errorf("starting cloud registry proxy: %w", proxyErr)
		}
		stopProxy = proxy.Close
		dialErr = proxy.LastDialError
		if runtime.GOOS == "linux" {
			addr = fmt.Sprintf("127.0.0.1:%d", proxy.Port())
		} else {
			addr = fmt.Sprintf("host.docker.internal:%d", proxy.Port())
		}
	}

	entry := &registryProxyEntry{addr: addr, dialErr: dialErr, ready: make(chan struct{})}
	DockerRegistryProxyAddrs[conn] = entry
	// AddCloser closes a late helper synchronously if shutdown has begun.
	// Release the cache lock before registration because cleanup takes it too.
	// Cache hits wait for registration so they cannot return a rejected proxy.
	DockerRegistryProxyCacheMu.Unlock()
	conn.AddCloser(CloseFunc(func() {
		DockerRegistryProxyCacheMu.Lock()
		entry.err = errors.New("selected device connection has closed")
		if DockerRegistryProxyAddrs[conn] == entry {
			delete(DockerRegistryProxyAddrs, conn)
		}
		DockerRegistryProxyCacheMu.Unlock()
		stopProxy()
	}))
	close(entry.ready)

	return entry.result(ctx)
}

// resolveRegistryForSwift is like resolveRegistry but for the Swift container
// plugin, which runs on the host (not inside a Docker VM). Because the host
// can resolve mDNS hostnames directly, we pass the original hostname through
// rather than resolving it to an IP. Only link-local addresses (USB) still
// need the TCP proxy.
func (builderHost *Builder) resolveRegistryForSwift(ctx context.Context, host string, port int) (registryAddr string, cleanup func(), dialErr func() error, err error) {
	resolved := builderHost.ResolveRegistryIP(host)
	if !IsLinkLocalIP(resolved) {
		// Use the original hostname (or bare IP) directly — mDNS-resolvable on the host.
		addr := host
		if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
			addr = "[" + addr + "]"
		}
		return fmt.Sprintf("%s:%d", addr, port), func() {}, func() error { return nil }, nil
	}

	// Link-local: proxy via 127.0.0.1 — Swift runs on the host, not in a VM.
	target := net.JoinHostPort(host, strconv.Itoa(port))
	proxy, err := builderHost.StartRegistryProxy(ctx, "127.0.0.1:0", target)
	if err != nil {
		return "", nil, nil, fmt.Errorf("starting registry proxy for link-local device: %w", err)
	}
	return fmt.Sprintf("127.0.0.1:%d", proxy.Port()), proxy.Close, proxy.LastDialError, nil
}

// ResolveRegistryForSwiftAgent resolves a registry address for the Swift
// container plugin to push to, alongside a dialErr accessor: after a push
// fails, callers can call dialErr() to check whether the underlying proxy
// (if any) ever failed to reach its target — e.g. connection refused because
// a Mac agent has no container runtime listening — and surface that instead
// of a generic build failure. dialErr is always safely callable (never nil)
// on a nil-error return.
func (builderHost *Builder) ResolveRegistryForSwiftAgent(ctx context.Context, conn *grpcclient.AgentConnection, port int) (registryAddr string, swiftUseMTLS bool, cleanup func(), dialErr func() error, err error) {
	port, err = builderHost.RegistryHostPortForAgent(ctx, conn, port)
	if err != nil {
		return "", false, nil, nil, err
	}
	registryDial, err := builderHost.RegistryDialerFor(conn)
	if err != nil {
		return "", false, nil, nil, err
	}
	if registryDial == nil {
		if conn.IsMTLS && !conn.IsLocalOperator {
			// Provisioned LAN device: the registry speaks HTTPS with a cert signed
			// by the Wendy Cloud Root CA, which is not in the macOS system keychain.
			// Stand up a local HTTP reverse proxy that terminates TLS with mTLS so
			// the Swift container plugin can push via plain HTTP on 127.0.0.1.
			certInfo := builderHost.registryCertForConnection(conn)
			if certInfo == nil {
				return "", false, nil, nil, failuref(ErrRegistryAuth, "mTLS connection but no CLI certificates available")
			}
			target := net.JoinHostPort(conn.Host, strconv.Itoa(port))
			keyPEM, keyErr := certInfo.PrivateKeyPEM()
			if keyErr != nil {
				return "", false, nil, nil, fmt.Errorf("loading client key: %w", keyErr)
			}
			proxy, proxyErr := builderHost.StartMTLSRegistryHTTPProxy(target, certInfo.PemCertificate, keyPEM, certInfo.PemCertificateChain)
			if proxyErr != nil {
				return "", false, nil, nil, fmt.Errorf("starting mTLS registry proxy for Swift: %w", proxyErr)
			}
			return fmt.Sprintf("127.0.0.1:%d", proxy.Port()), false, proxy.Close, proxy.LastDialError, nil
		}
		addr, addrCleanup, addrDialErr, addrErr := builderHost.resolveRegistryForSwift(ctx, conn.Host, port)
		return addr, false, addrCleanup, addrDialErr, addrErr
	}

	// Cloud tunnel. On a provisioned device the registry itself speaks TLS,
	// but registry tooling (containertool, Apple Container) treats a
	// 127.0.0.1 registry as plain HTTP — and the device's Wendy-CA cert
	// could never verify for the loopback address anyway. So terminate TLS
	// in the proxy: upgrade each tunneled connection with the CLI's client
	// certificate and hand the plugin a plain-HTTP loopback address
	// (swiftUseMTLS=false), mirroring the provisioned-LAN branch above.
	// Previously the raw TCP forward returned swiftUseMTLS=true, so the
	// plugin sent plain HTTP straight into the TLS listener and every
	// tunnel deploy to an enrolled device hung on GET /v2/ (WDY-1868).
	dial := func(ctx context.Context) (net.Conn, error) {
		return registryDial(ctx, port)
	}
	// This computer's key already wrapped a Closed device's dial in TLS.
	if conn.IsMTLS && !conn.IsLocalOperator {
		certInfo := builderHost.registryCertForConnection(conn)
		if certInfo == nil {
			return "", false, nil, nil, failuref(ErrRegistryAuth, "mTLS connection but no CLI certificates available")
		}
		keyPEM, keyErr := certInfo.PrivateKeyPEM()
		if keyErr != nil {
			return "", false, nil, nil, fmt.Errorf("loading client key: %w", keyErr)
		}
		tlsDial, tlsErr := TlsClientDialer(certInfo.PemCertificate, keyPEM, certInfo.PemCertificateChain, dial)
		if tlsErr != nil {
			return "", false, nil, nil, fmt.Errorf("preparing TLS dialer for tunneled registry: %w", tlsErr)
		}
		dial = tlsDial
	}

	proxy, proxyErr := StartRegistryProxyWithDialer(ctx, "127.0.0.1:0", dial)
	if proxyErr != nil {
		return "", false, nil, nil, fmt.Errorf("starting cloud registry proxy for Swift: %w", proxyErr)
	}
	return fmt.Sprintf("127.0.0.1:%d", proxy.Port()), false, proxy.Close, proxy.LastDialError, nil
}

// WendyRegistryServerVerifier returns a VerifyConnection callback that
// chain-validates the registry server's certificate against the Wendy CA.
//
// Wendy issues a single mutual-auth identity cert per principal, used for
// mTLS in both directions; when a device serves its registry it presents
// that identity cert, which carries clientAuth (mirrored by the agent-side
// verifier in agent/mtls) and NOT serverAuth. Requiring serverAuth therefore
// rejects a legitimately trusted device cert, so we accept either
// authentication EKU — but still require an authentication cert (rejecting
// e.g. codeSigning/emailProtection leaves) and full chain validation against
// the Wendy CA. The residual exposure (a clientAuth identity-cert holder
// impersonating the registry) requires MITM of the loopback-only proxy's
// connection to the device and is identical to the gRPC channel's trust
// model; the long-term fix is issuing device registry certs with a
// serverAuth EKU at the PKI layer.
func WendyRegistryServerVerifier(caPool *x509.CertPool) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("server presented no certificates")
		}
		intermediates := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			intermediates.AddCert(c)
		}
		opts := x509.VerifyOptions{
			Roots:         caPool,
			Intermediates: intermediates,
			KeyUsages: []x509.ExtKeyUsage{
				x509.ExtKeyUsageServerAuth,
				x509.ExtKeyUsageClientAuth,
			},
		}
		_, err := cs.PeerCertificates[0].Verify(opts)
		return err
	}
}

// TlsClientDialer wraps dial so every connection is upgraded to TLS with the
// given CLI client certificate before use. Hostname verification is skipped —
// device registry certs never carry the dialed (loopback/tunnel) address as a
// SAN — but the server chain is fully validated against the Wendy CA via
// wendyRegistryServerVerifier, matching startMTLSRegistryHTTPProxy.
func TlsClientDialer(certPEM, keyPEM, caPEM string, dial func(context.Context) (net.Conn, error)) (func(context.Context) (net.Conn, error), error) {
	tlsCert, err := certs.TLSKeyPair(certPEM, caPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("loading client certificate: %w", err)
	}
	caPool := x509.NewCertPool()
	if certs.AppendChainToPool(caPool, caPEM) == 0 {
		return nil, fmt.Errorf("no valid CA certificates found in caPEM")
	}
	tlsCfg := &tls.Config{
		// Hostname check only; full chain validation happens in VerifyConnection.
		InsecureSkipVerify: true, //nolint:gosec
		MinVersion:         tls.VersionTLS12,
		Certificates:       []tls.Certificate{tlsCert},
		VerifyConnection:   WendyRegistryServerVerifier(caPool),
	}
	return func(ctx context.Context) (net.Conn, error) {
		raw, dialErr := dial(ctx)
		if dialErr != nil {
			return nil, dialErr
		}
		tlsConn := tls.Client(raw, tlsCfg)
		if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
			raw.Close()
			return nil, fmt.Errorf("TLS handshake with device registry: %w", hsErr)
		}
		return tlsConn, nil
	}, nil
}

func (builderHost *Builder) ResolveRegistryForAppleContainer(ctx context.Context, conn *grpcclient.AgentConnection, port int) (registryAddr string, cleanup func(), useMTLS bool, dialErr func() error, err error) {
	port, err = builderHost.RegistryHostPortForAgent(ctx, conn, port)
	if err != nil {
		return "", nil, false, nil, err
	}
	if conn.RegistryDialer != nil || conn.IsMTLS {
		registryAddr, appleUseMTLS, cleanup, proxyDialErr, err := builderHost.ResolveRegistryForSwiftAgent(ctx, conn, port)
		if err != nil {
			return "", nil, false, nil, err
		}
		if appleUseMTLS {
			cleanup()
			return "", nil, false, nil, failuref(ErrRegistryAuth, "Apple Container builder cannot push directly to an mTLS registry over this connection; use --builder docker")
		}
		if !RegistryAddrUsesLoopback(registryAddr) {
			cleanup()
			return "", nil, false, nil, fmt.Errorf("Apple Container builder expected loopback registry proxy, got %q", registryAddr)
		}
		return registryAddr, cleanup, false, proxyDialErr, nil
	}

	targetHost := builderHost.ResolveRegistryIP(conn.Host)
	if IsLinkLocalIP(targetHost) {
		targetHost = conn.Host
	}
	target := net.JoinHostPort(targetHost, strconv.Itoa(port))
	proxy, proxyErr := builderHost.StartRegistryProxy(ctx, "127.0.0.1:0", target)
	if proxyErr != nil {
		return "", nil, false, nil, fmt.Errorf("starting Apple Container registry proxy: %w", proxyErr)
	}
	return fmt.Sprintf("127.0.0.1:%d", proxy.Port()), proxy.Close, false, proxy.LastDialError, nil
}

// RegistryUnavailableError is a build/push failure reinterpreted as "the Mac
// agent has no reachable container registry": the registry proxy recorded a
// refused dial, meaning nothing was listening on the device's registry port.
type RegistryUnavailableError struct {
	Host    string
	DialErr error
}

func (e *RegistryUnavailableError) Error() string {
	return fmt.Sprintf("the Mac agent at %s isn't running a container registry (%v); "+
		"install Docker, OrbStack, or Apple's `container` CLI on the Mac — or update the "+
		"Wendy agent there if a container runtime is already installed — to run Linux/WendyOS "+
		"apps on it, or set \"platform\": \"darwin\" in wendy.json to run this app natively on "+
		"the Mac instead", e.Host, e.DialErr)
}

func (e *RegistryUnavailableError) Unwrap() error { return e.DialErr }

func IsRegistryUnavailable(err error) bool {
	var r *RegistryUnavailableError
	return errors.As(err, &r)
}

// MaybeRegistryUnavailable reinterprets a build/push failure as "no registry on
// the Mac agent" when the registry proxy recorded a refused dial. Darwin-only:
// a Mac agent only runs a container registry when it found a Linux container
// backend at startup (or is too old to serve the LAN listener at all), whereas
// a WendyOS/Linux device always ships its container runtime as part of the OS —
// a refused connection there is an actual fault, not a missing optional
// dependency.
func MaybeRegistryUnavailable(agentOS, host string, dialErr func() error, buildErr error) error {
	if !strings.EqualFold(agentOS, appconfig.PlatformDarwin) || dialErr == nil {
		return buildErr
	}
	if de := dialErr(); IsDialRefused(de) {
		return &RegistryUnavailableError{Host: host, DialErr: de}
	}
	return buildErr
}

// IsDialRefused reports whether err looks like a TCP dial that was actively
// refused — i.e. nothing was listening on the target port at all — as opposed
// to a timeout, reset, or other network failure. Used to recognize "no
// container runtime running on the Mac agent" specifically, so the CLI can
// explain that instead of surfacing a raw dial/registry error.
func IsDialRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(err.Error(), "connection refused")
}

// mtlsRegistryHTTPProxy is a plain-HTTP reverse proxy that forwards requests
// to a provisioned device's HTTPS registry using mTLS. The Swift container
// plugin connects to 127.0.0.1:PORT via plain HTTP (with --allow-insecure-http)
// and this proxy handles TLS + client-cert authentication transparently.
type mtlsRegistryHTTPProxy struct {
	listener net.Listener
	server   *http.Server

	mu      sync.Mutex
	dialErr error
}

func (p *mtlsRegistryHTTPProxy) Port() int {
	return p.listener.Addr().(*net.TCPAddr).Port
}

func (p *mtlsRegistryHTTPProxy) Close() {
	_ = p.server.Close()
}

func (p *mtlsRegistryHTTPProxy) recordDialErr(err error) {
	p.mu.Lock()
	p.dialErr = err
	p.mu.Unlock()
}

// LastDialError returns the most recent error encountered while reaching the
// proxy's target (e.g. connection refused because the Mac agent has no
// container runtime listening), or nil if every request so far has reached it.
func (p *mtlsRegistryHTTPProxy) LastDialError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dialErr
}

func (builderHost *Builder) StartMTLSRegistryHTTPProxy(target, certPEM, keyPEM, caPEM string) (*mtlsRegistryHTTPProxy, error) {
	cert, err := certs.TLSKeyPair(certPEM, caPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parsing mTLS certificate: %w", err)
	}
	caPool := x509.NewCertPool()
	if certs.AppendChainToPool(caPool, caPEM) == 0 {
		return nil, fmt.Errorf("no valid CA certificates found in caPEM")
	}

	p := &mtlsRegistryHTTPProxy{}

	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "https"
			req.URL.Host = target
			req.Host = target
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return builderHost.Dial.DeviceLinkDial(ctx, addr)
			},
			TLSClientConfig: &tls.Config{
				Certificates: []tls.Certificate{cert},
				// Skip hostname verification: device registry certs are signed by
				// the Wendy CA but may not include the mDNS hostname as a SAN.
				// VerifyConnection performs full chain validation against the Wendy
				// CA instead.
				InsecureSkipVerify: true, //nolint:gosec
				MinVersion:         tls.VersionTLS12,
				VerifyConnection:   WendyRegistryServerVerifier(caPool),
			},
		},
		// The default ErrorHandler logs "http: proxy error: dial tcp ...: connect:
		// connection refused" straight to stderr for every failed request, which
		// reads like a CLI crash rather than "the agent has no container runtime
		// running". Record the error instead so the caller can surface one clear,
		// actionable message once the build actually fails, and silence the noisy
		// default log line (still returns 502 to the pushing client, same as
		// before — the caller establishes trust and gets attribution independent
		// of the request that failed).
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, handlerErr error) {
			p.recordDialErr(handlerErr)
			w.WriteHeader(http.StatusBadGateway)
		},
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p.listener = ln
	p.server = &http.Server{Handler: rp}
	go func() { _ = p.server.Serve(ln) }()
	return p, nil
}

// IsLinkLocalIP reports whether the given IP string (possibly bracketed) is a
// link-local unicast address (fe80::/10 for IPv6, 169.254.0.0/16 for IPv4).
func IsLinkLocalIP(ip string) bool {
	ip = strings.TrimPrefix(ip, "[")
	if idx := strings.Index(ip, "]"); idx >= 0 {
		ip = ip[:idx]
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	return addr.IsLinkLocalUnicast()
}

// RegistryProxyListenAddr is the address the host-side registry proxy binds to.
// It is always loopback: on Linux buildkitd uses host networking and reaches
// 127.0.0.1 directly; on macOS/Windows the Docker VM forwards
// host.docker.internal to the host's loopback. Binding loopback rather than
// 0.0.0.0 keeps the device registry tunnel off every other interface for the
// duration of a build (WDY-1168).
const RegistryProxyListenAddr = "127.0.0.1:0"

// RegistryProxy forwards TCP connections from a local port to a remote device
// registry. This bridges the gap between Docker Desktop's VM (which cannot
// route to link-local addresses) and the host machine (which can).
type RegistryProxy struct {
	Listener net.Listener
	target   string
	dial     func(context.Context) (net.Conn, error)
	cancel   context.CancelFunc
	done     chan struct{}

	mu      sync.Mutex
	dialErr error
}

func (builderHost *Builder) StartRegistryProxy(ctx context.Context, listenAddr string, target string) (*RegistryProxy, error) {
	return StartRegistryProxyWithDialer(ctx, listenAddr, func(ctx context.Context) (net.Conn, error) {
		return builderHost.Dial.DeviceLinkDial(ctx, target)
	}, target)
}

func StartRegistryProxyWithDialer(ctx context.Context, listenAddr string, dial func(context.Context) (net.Conn, error), target ...string) (*RegistryProxy, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}

	proxyCtx, cancel := context.WithCancel(ctx)
	p := &RegistryProxy{
		Listener: ln,
		dial:     dial,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	if len(target) > 0 {
		p.target = target[0]
	}

	go p.serve(proxyCtx)
	return p, nil
}

func (p *RegistryProxy) Port() int {
	return p.Listener.Addr().(*net.TCPAddr).Port
}

// Close stops the proxy and waits for its listener and active relays to exit.
func (p *RegistryProxy) Close() {
	p.cancel()
	p.Listener.Close()
	<-p.done
}

func (p *RegistryProxy) recordDialErr(err error) {
	p.mu.Lock()
	p.dialErr = err
	p.mu.Unlock()
}

// LastDialError returns the error from the most recent attempt to reach the
// proxy's target, or nil if that attempt succeeded (or none was made yet).
func (p *RegistryProxy) LastDialError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dialErr
}

func (p *RegistryProxy) serve(ctx context.Context) {
	defer close(p.done)
	var relays sync.WaitGroup
	defer relays.Wait()
	for {
		conn, err := p.Listener.Accept()
		if err != nil {
			return
		}
		relays.Add(1)
		go func() {
			defer relays.Done()
			p.forward(ctx, conn)
		}()
	}
}

func (p *RegistryProxy) forward(ctx context.Context, client net.Conn) {
	defer client.Close()
	// Cancellation must interrupt established transfers as well as dialing:
	// closing the listening socket alone leaves both io.Copy calls running.
	stopClient := context.AfterFunc(ctx, func() { client.Close() })
	defer stopClient()

	// Test-only fault injection: with probability WENDY_REGISTRY_CHAOS, drop the
	// connection before forwarding to simulate the device-registry tunnel
	// hiccuping under load (connection reset / broken pipe). Used to exercise the
	// build+push retry path (WDY-1690) on demand. Off (0) by default.
	if chaosProxyShouldDrop() {
		return
	}

	remote, err := p.dial(ctx)
	if err != nil {
		p.recordDialErr(err)
		return
	}
	// Clear any earlier failure so LastDialError reflects the latest attempt:
	// a transient refusal during builder bootstrap must not misclassify a later
	// healthy push as "registry unavailable".
	p.recordDialErr(nil)
	defer remote.Close()
	stopRemote := context.AfterFunc(ctx, func() { remote.Close() })
	defer stopRemote()

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(remote, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, remote); done <- struct{}{} }()
	<-done
	client.Close()
	remote.Close()
	<-done
}

// chaosProxyShouldDrop reports whether this proxied connection should be dropped
// for fault-injection testing, per the WENDY_REGISTRY_CHAOS probability (0..1).
// Returns false (no chaos) when unset, unparseable, or <= 0.
func chaosProxyShouldDrop() bool {
	v := os.Getenv("WENDY_REGISTRY_CHAOS")
	if v == "" {
		return false
	}
	p, err := strconv.ParseFloat(v, 64)
	if err != nil || p <= 0 {
		return false
	}
	return rand.Float64() < p
}

// SplitIPv6RegistryAddr checks if registryAddr is a bracketed IPv6 address
// (e.g. "[fe80::1%en0]:5000") and, if so, returns a hostname alias
// ("wendy-registry:<port>") as the effective address and the bare IPv6 IP
// (zone stripped) for use in /etc/hosts. For non-IPv6 addresses, the input
// is returned unchanged and ipv6IP is empty.
func SplitIPv6RegistryAddr(registryAddr string) (effectiveAddr, ipv6IP string) {
	idx := strings.Index(registryAddr, "]:")
	if idx == -1 {
		return registryAddr, ""
	}
	raw := registryAddr[1:idx]
	port := registryAddr[idx+2:]
	if addr, err := netip.ParseAddr(raw); err == nil {
		ipv6IP = addr.WithZone("").String()
	} else {
		ipv6IP = raw
	}
	return "wendy-registry:" + port, ipv6IP
}

// ResolveRegistryIP resolves a host string to an IP address suitable for use
// inside a Docker buildkit container. It prefers routable addresses but may
// fall back to a zone-less link-local IPv6 address as a last resort.
//
// It handles three cases:
//  1. Hostname — resolved via DNS, preferring IPv4 over IPv6 link-local.
//  2. IPv6 with zone ID (fe80::…%en0) — detected via netip.ParseAddr and
//     returned with the zone stripped (zones are host-specific and don't
//     exist inside the builder container's network namespace).
//  3. Any other IP — returned as-is.
func (builderHost *Builder) ResolveRegistryIP(host string) string {
	// netip.ParseAddr handles zone IDs; net.ParseIP does not.
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.WithZone("").String()
	}

	// Not a bare IP — treat as hostname and resolve.
	if net.ParseIP(host) == nil {
		if resolved := builderHost.resolveHostPreferRoutable(host); resolved != "" {
			return resolved
		}
	}
	return host
}

// resolveHostPreferRoutable resolves a hostname and returns the best address
// for use inside a Docker container. It prefers, in order:
//  1. IPv4 addresses (from DNS)
//  2. Global/ULA IPv6 addresses
//  3. IPv4 discovered via ARP/NDP correlation (when DNS only returns link-local IPv6)
//  4. Link-local IPv6 (stripped of zone ID, as a last resort)
func (builderHost *Builder) resolveHostPreferRoutable(hostname string) string {
	addrs, err := net.LookupHost(hostname)
	if err != nil || len(addrs) == 0 {
		// The shipped CGO_ENABLED=0 binary can't resolve ".local" via the OS
		// resolver; fall back to an mDNS browse so a device reached by its
		// ".local" name still resolves for registry use (issue #1155).
		if ip := builderHost.Dial.ResolveMDNSHost(context.Background(), hostname); ip != "" {
			addrs = []string{ip}
		} else {
			return ""
		}
	}

	// Scan all addresses before returning — IPv4 may appear after global IPv6
	// in the list (e.g. net.LookupHost on macOS returns AAAA records first).
	var globalIPv6, fallbackLinkLocal string
	for _, a := range addrs {
		addr, parseErr := netip.ParseAddr(a)
		if parseErr != nil {
			continue
		}
		if addr.Is4() {
			return a // IPv4 is always preferred
		}
		if !addr.IsLinkLocalUnicast() {
			if globalIPv6 == "" {
				globalIPv6 = addr.WithZone("").String()
			}
		} else if fallbackLinkLocal == "" {
			fallbackLinkLocal = addr.WithZone("").String()
		}
	}

	if globalIPv6 != "" {
		return globalIPv6
	}

	// DNS returned only link-local IPv6 — this is unroutable from Docker
	// containers (zone IDs are host-specific). As a fallback, try to find
	// the device's IPv4 address by looking up the interface for its IPv6
	// link-local neighbor entry, then selecting an IPv4 neighbor on that
	// same interface. This is common for USB-connected devices where
	// mDNS only advertises an AAAA record but the device also has an
	// IPv4 link-local address (169.254.x.x).
	if fallbackLinkLocal != "" {
		if ipv4 := findIPv4ViaNeighborTable(fallbackLinkLocal); ipv4 != "" {
			return ipv4
		}
	}

	return fallbackLinkLocal // link-local without zone as last resort
}

// findIPv4ViaNeighborTable tries to find the IPv4 address of a device known
// by its IPv6 link-local address. It looks up the network interface from the
// NDP table, then finds any IPv4 neighbor on that same interface. This works
// because USB point-to-point links typically have only one peer.
//
// Note: MAC correlation is not used because USB RNDIS/ECM adapters often
// assign different MACs to the IPv4 and IPv6 virtual interfaces.
// Returns "" if no IPv4 address can be found.
func findIPv4ViaNeighborTable(ipv6LinkLocal string) string {
	// Use a context that is canceled on interrupt signals (e.g., Ctrl+C),
	// while still enforcing a maximum 2-second timeout for the lookup.
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, cancel := context.WithTimeout(sigCtx, 2*time.Second)
	defer cancel()

	var candidate string
	switch runtime.GOOS {
	case "darwin":
		candidate = findIPv4NeighborDarwin(ctx, ipv6LinkLocal)
	case "linux":
		candidate = findIPv4NeighborLinux(ctx, ipv6LinkLocal)
	default:
		return ""
	}

	if candidate == "" {
		return ""
	}

	addr, err := netip.ParseAddr(candidate)
	if err != nil || !addr.Is4() {
		return ""
	}

	// Only accept IPv4 link-local (169.254.0.0/16) addresses here to reduce
	// the risk of correlating the IPv6 link-local to the wrong peer on
	// multi-peer interfaces (e.g., Wi-Fi/Ethernet).
	linkLocalPrefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{169, 254, 0, 0}), 16)
	if !linkLocalPrefix.Contains(addr) {
		return ""
	}

	return addr.String()
}

// findIPv4NeighborDarwin looks up the IPv4 address for a device on macOS.
// It finds the interface from the NDP table, then returns the first IPv4
// neighbor on that interface that isn't a local address.
func findIPv4NeighborDarwin(ctx context.Context, ipv6LinkLocal string) string {
	// Step 1: Find the interface from the NDP table.
	// ndp -an output: "fe80::1%en6  aa:bb:cc:dd:ee:ff  en6  23h49m  S  R"
	ndpOut, err := neighborExecCommandContext(ctx, "ndp", "-an").Output()
	if err != nil {
		return ""
	}

	var iface string
	for _, line := range strings.Split(string(ndpOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		addrField := fields[0]
		if idx := strings.Index(addrField, "%"); idx >= 0 {
			addrField = addrField[:idx]
		}
		if addrField != ipv6LinkLocal {
			continue
		}
		iface = fields[2]
		break
	}
	if iface == "" {
		return ""
	}

	// Build a set of local IPv4 addresses on this interface so we can
	// skip them. The ARP table includes "permanent" entries for the
	// host's own addresses which must not be returned as the device IP.
	localAddrs := make(map[string]bool)
	if netIface, ifErr := net.InterfaceByName(iface); ifErr == nil {
		if addrs, addrErr := netIface.Addrs(); addrErr == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
					localAddrs[ipNet.IP.String()] = true
				}
			}
		}
	}

	// Step 2: Find a non-local IPv4 neighbor on the same interface.
	// arp -an -i en6 output: "? (169.254.189.250) at aa:bb:cc:dd:ee:ff on en6 ..."
	arpOut, err := neighborExecCommandContext(ctx, "arp", "-an", "-i", iface).Output()
	if err != nil {
		return ""
	}

	for _, line := range strings.Split(string(arpOut), "\n") {
		start := strings.Index(line, "(")
		end := strings.Index(line, ")")
		if start >= 0 && end > start {
			ip := line[start+1 : end]
			if localAddrs[ip] {
				continue
			}
			if parsed, parseErr := netip.ParseAddr(ip); parseErr == nil && parsed.Is4() {
				return ip
			}
		}
	}

	return ""
}

// findIPv4NeighborLinux looks up the IPv4 address for a device on Linux.
// It finds the interface from the IPv6 neighbor table, then returns the
// first non-local IPv4 neighbor on that interface.
func findIPv4NeighborLinux(ctx context.Context, ipv6LinkLocal string) string {
	// Step 1: Find the interface from ip -6 neigh.
	// Output: "fe80::1 dev eth0 lladdr aa:bb:cc:dd:ee:ff STALE"
	// Parse the target IPv6 address once and strip any zone.
	targetAddr, targetErr := netip.ParseAddr(ipv6LinkLocal)
	if targetErr == nil {
		targetAddr = targetAddr.WithZone("")
	}

	neighOut, err := buildprocess.Output(ctx, exec.CommandContext(ctx, "ip", "-6", "neigh", "show"))
	if err != nil {
		return ""
	}

	var iface string
	for _, line := range strings.Split(string(neighOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		// The first field should be the IPv6 neighbor address, possibly with a zone (e.g., "%eth0").
		addrStr := fields[0]
		if zoneIdx := strings.Index(addrStr, "%"); zoneIdx >= 0 {
			addrStr = addrStr[:zoneIdx]
		}

		parsedAddr, parseErr := netip.ParseAddr(addrStr)
		if parseErr != nil || !parsedAddr.Is6() || targetErr != nil {
			continue
		}
		parsedAddr = parsedAddr.WithZone("")
		if parsedAddr != targetAddr {
			continue
		}

		for i, f := range fields {
			if f == "dev" && i+1 < len(fields) {
				iface = fields[i+1]
				break
			}
		}
		if iface != "" {
			break
		}
	}
	if iface == "" {
		return ""
	}

	// Build a set of local IPv4 addresses on this interface.
	localAddrs := make(map[string]bool)
	if netIface, ifErr := net.InterfaceByName(iface); ifErr == nil {
		if addrs, addrErr := netIface.Addrs(); addrErr == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
					localAddrs[ipNet.IP.String()] = true
				}
			}
		}
	}

	// Step 2: Find a non-local IPv4 neighbor on the same interface.
	// Output: "169.254.189.250 dev usb0 lladdr aa:bb:cc:dd:ee:ff REACHABLE"
	arpOut, err := buildprocess.Output(ctx, exec.CommandContext(ctx, "ip", "-4", "neigh", "show", "dev", iface))
	if err != nil {
		return ""
	}

	for _, line := range strings.Split(string(arpOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			ip := fields[0]
			if localAddrs[ip] {
				continue
			}
			if parsed, parseErr := netip.ParseAddr(ip); parseErr == nil && parsed.Is4() {
				return ip
			}
		}
	}

	return ""
}
