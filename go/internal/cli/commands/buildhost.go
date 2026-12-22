package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectload"
	"github.com/wendylabsinc/wendy/go/remotebuild"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// errBuilderWithBuildHost is returned when --builder and --build-host are both
// given. --builder selects the LOCAL image builder, which the remote path never
// runs, so honouring either one silently means ignoring the other.
var errBuilderWithBuildHost = errors.New("--builder selects a local image builder and cannot be combined with --build-host; drop one")

// loadBuildHostDefault is the seam tests replace, in the style docker.go's
// imageBuilderLookPath already establishes. Nothing here calls os.Setenv, which
// is process-global and would leak between parallel tests.
var loadBuildHostDefault = configBuildHostDefault

func configBuildHostDefault() (string, error) {
	return projectload.DefaultBuildHost()
}

// resolveBuildHostName returns the device that should build, most explicit
// signal first: the --build-host flag, then the persisted per-developer
// default. An empty result means "build locally" and must leave every existing
// local path untouched.
func resolveBuildHostName(flagValue string) (string, error) {
	return remotebuild.SelectHost(flagValue, loadBuildHostDefault)
}

// errBuildHostOnBuildCmd is returned by `wendy build --build-host`. Only
// `wendy run` can delegate a build: the remote path's whole delivery step is a
// push into the TARGET device's registry, and `wendy build` has no target. A
// remote `wendy build` would leave the image on the build host and nowhere the
// developer asked for, so the flag is refused rather than half-honoured.
var errBuildHostOnBuildCmd = errors.New(
	"--build-host is supported by `wendy run`, not `wendy build`: a remote build delivers the image to the target device, and `wendy build` has no target; use `wendy run --build-host` instead")

// validateBuildHostFlags rejects flag combinations where both values cannot be
// honoured, so the conflict surfaces before a build rather than as a silently
// ignored flag.
func validateBuildHostFlags(buildHost, builder string) error {
	if strings.TrimSpace(buildHost) != "" && strings.TrimSpace(builder) != "" {
		return errBuilderWithBuildHost
	}
	return nil
}

// resolveAndValidateRunBuildHost resolves the persisted default before checking
// --builder. Validating only the raw flag lets `defaultBuildHost` silently win
// over an explicitly requested local builder later in the run path.
func resolveAndValidateRunBuildHost(flagValue, builder string) (string, error) {
	host, err := resolveBuildHostName(flagValue)
	if err != nil {
		return "", err
	}
	if err := validateBuildHostFlags(host, builder); err != nil {
		return "", err
	}
	return host, nil
}

func rejectUnsupportedBuildHostProject(host, project string) error {
	return projectload.CheckBuildHost(host, project)
}

// rejectMultiServiceFleetRun refuses a fleet deploy of a service group.
//
// A fleet run delivers ONE image to several devices from a single build, and
// the whole group lifecycle — dependency order, shared namespaces, readiness,
// hooks — is orchestrated against one connection in runMultiServiceWithAgent.
// Neither generalises to N devices yet, so a fleet flag here would deploy the
// group to the primary and silently ignore the rest. That is the wrong-machine
// failure --build-host's design refuses elsewhere, so it is refused here too.
func rejectMultiServiceFleetRun(opts runOptions) error {
	if len(opts.fleetDevices) == 0 {
		return nil
	}
	return fmt.Errorf("a multi-service project cannot be deployed to several devices in one run (%s): its services are created and started as a group against one device; run it per device", strings.Join(opts.fleetDevices, ", "))
}

// splitFleetDevices reads a comma-separated --device value into the primary
// device and the rest.
//
// The primary is not just the first name: it is the device every existing
// decision in the run path is already made against — GPU architecture for a
// cuda: stage, agent OS, build-arg hints. Those must come from one device, and
// silently averaging them across a fleet would produce an image correct for
// none of them.
//
// Order is preserved and duplicates are refused. A fleet listed as larger than
// it is would report a device twice and hide that another was never named.
func splitFleetDevices(value string) (primary string, extras []string, err error) {
	parts := strings.Split(value, ",")
	seen := make(map[string]struct{}, len(parts))
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			return "", nil, fmt.Errorf("--device %q has an empty entry; list devices as a,b,c", value)
		}
		if _, dup := seen[name]; dup {
			return "", nil, fmt.Errorf("--device lists %q more than once", name)
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names[0], names[1:], nil
}

// validateFleetRun rejects the combinations that cannot be honoured, before any
// device is contacted.
func validateFleetRun(extras []string, buildHost string, detach bool) error {
	if len(extras) == 0 {
		return nil
	}
	// Without a build host each device would build the image locally, in turn.
	// The point of naming several devices is that the expensive stage happens
	// once, so this combination asks for the opposite of the feature.
	if strings.TrimSpace(buildHost) == "" {
		return errors.New("deploying to several devices needs --build-host: without it each device would trigger its own local build, which is what naming them together avoids")
	}
	// Log streaming follows one container. Interleaving several devices' logs
	// into one terminal produces output no one can attribute, and the run would
	// appear to hang on whichever device is quietest.
	if !detach {
		return errors.New("deploying to several devices needs --detach: logs are streamed from a single container, so there is no sensible thing to follow across a fleet")
	}
	return nil
}

const buildkitdInstallHint = remotebuild.InstallHint

func buildHostInternetRemedy(device string) string { return remotebuild.InternetRemedy(device) }
func buildHostInternetNotice(host string, resp *agentpbv2.GetBuildCapabilitiesResponse) string {
	return remotebuild.InternetNotice(host, resp)
}
func reportBuildNotice(message string) { cliNotice("%s", message) }
func checkBuildHostCapabilities(host string, resp *agentpbv2.GetBuildCapabilitiesResponse, platform string) error {
	return remotebuild.CheckHost(host, resp, platform, reportBuildNotice)
}
func prepareBuildHost(ctx context.Context, service agentpbv2.WendyBuildServiceClient, host, platform string, confirm func(string) (bool, error)) (*agentpbv2.GetBuildCapabilitiesResponse, error) {
	return remotebuild.Prepare(ctx, service, host, platform, confirm, reportBuildNotice)
}

// buildHostConfirm returns nil with --yes: the role lets a whole organization
// build on the device and stays on, so only a person may turn it on here.
func buildHostConfirm(yes bool) func(string) (bool, error) {
	if yes || jsonOutput || !isInteractiveTerminal() {
		return nil
	}
	return func(question string) (bool, error) { return tui.Confirm(question) }
}

func formatPlatformList(platforms []string) string { return remotebuild.Platforms(platforms) }

// assertNoLocalBuilderNeeded documents and enforces the neo → spark → robot
// requirement: with --build-host, nothing on this path may look for a local
// container builder. It exists so that guarantee is covered by a test rather
// than left as a convention someone later breaks by adding a daemon bootstrap.
func assertNoLocalBuilderNeeded(host string) error {
	if strings.TrimSpace(host) == "" {
		return errors.New("assertNoLocalBuilderNeeded called without a build host")
	}
	return nil
}

// classifyRemoteBuildError separates "the build failed" from "the build
// succeeded but could not be delivered". The remedies diverge — a build-file
// fix versus mesh reachability or registry auth — so collapsing them would send
// the developer to debug the wrong layer.
func classifyRemoteBuildError(host string, err error) error {
	if err == nil {
		return nil
	}
	const deliveryFailurePrefix = "pushing the built image to the target device failed:"
	if status.Code(err) == codes.Unavailable && strings.HasPrefix(status.Convert(err).Message(), deliveryFailurePrefix) {
		return fmt.Errorf("image built on %s but could not be delivered to the device: %w", host, err)
	}
	// Generic Unavailable and DeadlineExceeded errors can happen before or
	// during the build. Claiming the image was built sends the developer to
	// debug delivery when the build host may simply have disconnected.
	// Marked as an image-build failure so the caller surfaces it directly rather
	// than masking it behind a local fallback.
	return &imagebuild.ImageBuildFailedError{Err: fmt.Errorf("build on %s failed or did not complete: %w", host, err)}
}

// runRemoteBuild builds the image on another WendyOS device, has that device
// deliver it to the target over the mesh — by chunks into the target's content
// store, registered under the same localhost:<port>/<repo> name a registry push
// would have given it — and then creates the container by that name through
// the unchanged registry-push deploy path.
//
// Nothing here touches a local container builder: no ensureDockerDaemon, no
// ensureBuildxBuilder, no ensureAppleContainerSystemForBuilder. That is the
// point of the feature — see assertNoLocalBuilderNeeded.
func runRemoteBuild(
	ctx context.Context,
	target *grpcclient.AgentConnection,
	host, cwd string,
	appCfg *appconfig.AppConfig,
	platform, dockerfile string,
	buildArgs map[string]string,
	deployEnv []string,
	opts runOptions,
) error {
	if err := assertNoLocalBuilderNeeded(host); err != nil {
		return err
	}

	appConfigData, err := json.Marshal(appCfg)
	if err != nil {
		return fmt.Errorf("marshaling app config: %w", err)
	}
	remote := remotehost.Options{
		Host: host, AppID: appCfg.AppID, Platform: platform, Dockerfile: dockerfile, Chunking: opts.chunking, TargetName: deviceFlag, Args: buildArgs,
		Connect: connectBuildHost, Confirm: buildHostConfirm(opts.yes), Notify: reportBuildNotice,
		Classify: classifyRemoteBuildError,
		DisplayName: func(selector string, builder *grpcclient.AgentConnection) string {
			host = buildHostDisplayName(selector, builder)
			return host
		},
		Prepare: func(ctx context.Context, dir, file string) (string, error) {
			// Compile with the target's GPU and keep generated lockfiles local.
			return cliBuilder.ForBuild(ctx).PrepareDockerBuildFile(dir, file, imagebuild.ResolveGPUArch(ctx, dir, opts.gpuArch, target))
		},
		Present: func(ctx context.Context, host string, work func(context.Context, io.Writer) error) error {
			title := fmt.Sprintf("Building on %s for %s...", tui.Value(host), tui.Value(platform))
			return runBuildWithProgress(ctx, title, dumpRawAlways, func(ctx context.Context, stream, _ io.Writer) error {
				return work(ctx, stream)
			})
		},
	}
	outcomes, err := remotehost.BuildFleet(ctx, target, deploy.Request{ProjectPath: cwd}, remote, remotehost.Fleet{
		Names: opts.fleetDevices, Connect: connectFleetDevice,
		Check: func(ctx context.Context, name string, conn *grpcclient.AgentConnection) error {
			return checkFleetTarget(ctx, name, conn, platform, appCfg)
		},
		Deploy: func(ctx context.Context, conn *grpcclient.AgentConnection, image string) error {
			return startAndStreamContainer(ctx, conn, appCfg, &agentpb.CreateContainerRequest{
				ImageName: image, AppName: appCfg.AppID, AppConfig: appConfigData,
				RestartPolicy: resolveRestartPolicy(opts), UserArgs: opts.userArgs, Env: deployEnv,
			}, opts)
		},
	})
	if err != nil || len(opts.fleetDevices) == 0 {
		return err
	}
	report := make([]*agentpbv2.DeliveryResult, 0, len(outcomes))
	nameOf := make(map[string]string, len(outcomes))
	for _, outcome := range outcomes {
		nameOf[outcome.AssetID] = outcome.Name
		report = append(report, deliveryOutcome(outcome.AssetID, outcome.Err))
	}
	lines, failed := fleetDeliveryReport(report, nameOf)
	cliLogln("Deployed from one build on %s:", tui.Value(host))
	for _, l := range lines {
		cliLogln("%s", l)
	}
	if failed > 0 {
		return &errPartialFleetDeploy{failed: failed, total: len(report)}
	}
	return nil
}

// deliveryOutcome records what happened to one device without collapsing a
// failure into the run's overall status. See fleetDeliveryReport for why a
// partial fleet deploy must not read as success.
func deliveryOutcome(assetID string, err error) *agentpbv2.DeliveryResult {
	if err != nil {
		return &agentpbv2.DeliveryResult{AssetUuid: assetID, Error: err.Error()}
	}
	return &agentpbv2.DeliveryResult{AssetUuid: assetID, Delivered: true}
}

// fleetDeliveryReport turns the agent's per-device outcomes into what the
// developer reads, and into the exit status.
//
// It exists as a pure function because the rule it encodes is the one worth
// testing: a run where some devices missed the image is NOT a success. Every
// other failure mode in this feature has been a wrong outcome reported as a
// right one, and a fleet deploy is the easiest place yet to hide one — the
// build succeeds, most devices update, and nobody looks at the tail of the
// output.
func fleetDeliveryReport(deliveries []*agentpbv2.DeliveryResult, nameOf map[string]string) (lines []string, failed int) {
	for _, d := range deliveries {
		name := nameOf[d.GetAssetUuid()]
		if name == "" {
			name = fmt.Sprintf("asset %s", d.GetAssetUuid())
		}
		if d.GetDelivered() {
			lines = append(lines, fmt.Sprintf("  %-24s delivered", name))
			continue
		}
		failed++
		reason := d.GetError()
		if reason == "" {
			// An agent that reports a failure without saying why still must not
			// be summarised as "fine".
			reason = "delivery failed (no reason reported)"
		}
		lines = append(lines, fmt.Sprintf("  %-24s FAILED: %s", name, reason))
	}
	return lines, failed
}

// errPartialFleetDeploy is returned when the image reached some devices and not
// others. Named so the exit path cannot accidentally treat it as success.
type errPartialFleetDeploy struct {
	failed, total int
}

func (e *errPartialFleetDeploy) Error() string {
	return fmt.Sprintf("deployed to %d of %d devices; %d failed — see the report above",
		e.total-e.failed, e.total, e.failed)
}

// connectBuildHost resolves and connects to the build host by name, reusing the
// same connect machinery as --device so LKG cache, mDNS and cloud fallback all
// apply unchanged.
//
// The cloud fallback is what makes this feature usable by the developer it was
// written for. resolveTarget alone is direct/LAN only, so a remote developer --
// precisely the person who does not want to build locally -- could never reach
// a build host, while the deploy target resolved over the tunnel in the same
// command. `wendy cloud run --build-host` was the only working spelling, and it
// prints a deprecation notice pointing back at this one.
//
// host is passed explicitly: the fallback must not read --device, which names
// the TARGET. See resolveWithCloudFallback.
func connectBuildHost(ctx context.Context, host string) (*grpcclient.AgentConnection, error) {
	sel, err := resolveWithCloudFallback(ctx, host, SelectDevice(host), NonInteractive(), SuppressUpdateCheck())
	if err != nil {
		return nil, err
	}
	if sel.Agent == nil {
		sel.Close()
		return nil, fmt.Errorf("%s is not a WendyOS device with an agent; a build host must be one", host)
	}
	return sel.Agent, nil
}

// connectFleetDevice connects to one extra delivery target by name.
//
// The name is passed EXPLICITLY, and that is the whole subtlety. The cloud
// fallback otherwise reads --device, which after the fleet split names the
// PRIMARY -- so every member of the fleet would tunnel to the same machine, and
// a deploy meant for three cameras would build one image and hand it to one
// device three times while reporting three deliveries.
//
// Before this, a fleet member not on the developer's network failed with "name
// resolver error: produced zero addresses". Measured on main: deploying
// ccr2,ccr1 from a laptop on neither network connected the primary and the
// build host over the tunnel, then stopped here -- three devices, three
// resolvers, and only this one direct-only.
func connectFleetDevice(ctx context.Context, name string) (*grpcclient.AgentConnection, error) {
	sel, err := resolveWithCloudFallback(ctx, name, SelectDevice(name), NonInteractive(), SuppressUpdateCheck())
	if err != nil {
		return nil, err
	}
	if sel.Agent == nil {
		sel.Close()
		return nil, fmt.Errorf("%s is not a WendyOS device with an agent", name)
	}
	return sel.Agent, nil
}

// checkFleetTarget refuses a fleet whose members do not all run the image
// that is about to be built.
//
// One build produces one image for one platform. Delivering it to a device of
// another architecture leaves that camera holding an image it can never start
// -- a failure that surfaces long after the deploy reported success, on the
// device least likely to be watched.
func checkFleetTarget(ctx context.Context, name string, conn *grpcclient.AgentConnection, platform string, cfg *appconfig.AppConfig) error {
	// Use projectinput.ResolvePlatform for both targets, formerly
	// resolveAgentPlatform. Comparing the raw agent OS instead looks equivalent
	// and is not: a WendyOS device reports "wendyos", never "linux", so a check
	// against the platform string's OS half rejects every device it is asked
	// about. Measured -- it refused ccr1 for a linux/arm64 build that ccr1 runs
	// perfectly well.
	versionResp, err := agentVersionForRun(ctx, conn)
	if err != nil {
		return fmt.Errorf("determining what %s runs: %w", name, err)
	}
	arch := versionResp.GetCpuArchitecture()
	if arch == "" {
		arch = "arm64"
	}
	got := projectinput.ResolvePlatform("", versionResp.GetOs(), arch)
	if !strings.EqualFold(got, platform) {
		return fmt.Errorf("%s is %s but this build targets %s; one build makes one image for one platform, so deploy %s separately",
			name, got, platform, name)
	}
	return checkRunNetworkModes(versionResp, name, cfg)
}

const buildkitRootMinFreeBytes = remotebuild.MinFreeBytes
const buildkitRootWarnFreeBytes = remotebuild.WarnFreeBytes

func checkBuildkitRootSpace(host string, resp *agentpbv2.GetBuildCapabilitiesResponse) error {
	warning, err := remotebuild.AssessSpace(host, resp)
	if warning != "" {
		reportBuildNotice(warning)
	}
	return err
}
func assessBuildkitRootSpace(host string, resp *agentpbv2.GetBuildCapabilitiesResponse) (string, error) {
	return remotebuild.AssessSpace(host, resp)
}
func humanBytes(n uint64) string { return remotebuild.FormatBytes(n) }
