package commands

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// deviceFingerprintKey derives a stable per-device key from the agent version
// response. The agent's public key is the most stable identifier when present;
// otherwise we fall back to a generic key (the worst case is that two devices
// without public keys share a fingerprint slot and occasionally rebuild).
func deviceFingerprintKey(v *agentpb.GetAgentVersionResponse) string {
	return projectcheck.DeviceFingerprintKey(v)
}

// removeDeployFingerprint forgets a previously verified deployment. Paths that
// cannot report the content they delivered use this after a successful push so
// a later run cannot authorize a skip from layer identities that describe the
// image which preceded it.
func removeDeployFingerprint(appID, deviceKey string) {
	p, err := imagebuild.DeployFingerprintPath(appID, deviceKey)
	if err != nil {
		return
	}
	// Best-effort: failure to remove an optimization hint must not turn a
	// successful deployment into a failed one.
	_ = os.Remove(p)
}

// errBasesNotPinned means the Dockerfile builds FROM a mutable tag, so no
// persistent build skip is possible and its build context is never hashed.
var errBasesNotPinned = errors.New("persistent build skip requires digest-pinned base images")

// singleServiceDesiredHash is the fingerprint runWithAgent compares and
// records: the build-input hash combined with the container's runtime
// identity. It returns errBasesNotPinned, without hashing the context, for a
// Dockerfile that builds FROM a mutable tag.
func singleServiceDesiredHash(cwd, dockerfile, platform, backend string, buildArgs map[string]string, deployEnv []string, appCfg *appconfig.AppConfig, opts runOptions) (string, error) {
	inputHash, pinned, err := cliBuilder.PinnedBuildInputHash(cwd, dockerfile, platform, backend, buildArgs, deployEnv)
	if err != nil {
		return "", err
	}
	if !pinned {
		return "", errBasesNotPinned
	}
	return imagebuild.ComputeDeployDesiredHash(inputHash, appCfg, opts.userArgs, deployEnv, resolveRestartPolicy(opts))
}

// tryDeployFastPath returns false when the deployment cannot be verified and
// the normal build path should run. Once verified, it returns true and handles
// the requested lifecycle, including foreground logs. Lifecycle errors are
// returned with true so they cannot trigger a redundant build and redeploy.
func tryDeployFastPath(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, deviceKey, inputHash string, opts runOptions) (bool, error) {
	fp, ok := imagebuild.LoadDeployFingerprint(appCfg.AppID, deviceKey)
	if !ok || fp.InputHash != inputHash {
		return false, nil
	}

	// Unchanged inputs are necessary but not sufficient: the device must still
	// hold the image content we pushed last time. Without this check a skip can
	// leave the device running a stale/partial image while the CLI reports
	// success (WDY-1824) — e.g. blobs GC'd, a half-completed push, or a rebuilt
	// local base image that never changed the input hash.
	if !deviceHasAllLayers(ctx, conn, fp.LayerDiffIDs) {
		return false, nil
	}

	container, err := lookupAppContainer(ctx, conn, appCfg.AppID)
	if err != nil || container == nil {
		// Device unreachable for the query or app no longer present — rebuild.
		return false, nil
	}
	state := container.GetRunningState()
	if state != agentpb.AppRunningState_RUNNING && container.GetAppVersion() != "" && container.GetAppVersion() != agentAppVersion(appCfg) {
		// A stopped container of another version is another deployment's,
		// whatever this machine's fingerprint says. Starting it would make it
		// this run's app, and its version would then read as a replacement
		// (startedAppBaseline) — so deploy this project instead.
		return false, nil
	}

	if !opts.detach {
		cliLogln("No changes detected; reusing existing %s.", containerDisplayName(appCfg))
		if state == agentpb.AppRunningState_RUNNING {
			if opts.isWatch() {
				cmd := runPostStartIfReady(ctx, opts.watchState.hookContext(ctx), conn, appCfg, opts)
				opts.watchState.reapCommand(cmd)
				return true, nil
			}
			// The follow's baseline is this lookup: taken before following
			// starts, so a later replacement cannot be mistaken for it.
			return true, followExistingContainer(ctx, conn, appCfg, opts, observedAppBaseline(container))
		}
		return true, startExistingContainer(ctx, conn, appCfg, opts)
	}

	if state == agentpb.AppRunningState_RUNNING {
		cliLogln("No changes detected; %s is already up to date and running.", containerDisplayName(appCfg))
		if opts.waitReady {
			// This run did not start the app: restarts it already had are
			// not this run's to report.
			return true, waitReadyAfterDetachedStart(ctx, conn, appCfg, opts, observedAppBaseline(container))
		}
		// Detached deploys don't run host-side postStart or block on readiness; see
		// runPostStartIfReady's doc comment. The container is untouched, so the
		// agent-side hook cannot re-run either.
		return true, opts.reportDetachedRun(ctx, conn, appCfg.AppID, appCfg)
	}

	// Present but stopped — start it without rebuilding. Mirror the normal
	// detached deploy path so the fast path stays a transparent optimization:
	// attach the agent-side postStart hook to the start RPC (via context
	// metadata). Detached deploys do not fire the host-side postStart hook.
	stream, err := conn.ContainerService.StartContainer(contextWithPostStartAgentHook(ctx, appCfg), &agentpb.StartContainerRequest{
		AppName:       appCfg.AppID,
		RestartPolicy: resolveRestartPolicy(opts),
	})
	if err != nil {
		return true, deviceRefusalOr(err, "starting existing container")
	}
	// Creating the stream does not acknowledge task.Start. Keep the RPC alive
	// through Started, including any preceding output, before closing the CLI.
	if err := awaitStarted(stream); err != nil {
		return true, deviceRefusalOr(err, "waiting for existing container start")
	}
	opts.reportDeployStarted()
	cliLogln("No changes detected; started existing %s.", containerDisplayName(appCfg))
	if opts.waitReady {
		drainDetachedStartOutput(stream)
		return true, waitReadyAfterDetachedStart(ctx, conn, appCfg, opts, startedAppBaseline(appCfg))
	}
	return true, opts.reportDetachedRun(ctx, conn, appCfg.AppID, appCfg)
}

// containerExitDetail returns a short human summary of why appID's container
// stopped (e.g. "container crashed (exit 1)"), or "" if it's running, the cause
// wasn't recorded, or the lookup fails. Best-effort — it exists only to enrich
// a readiness failure, so it must never itself error out the deploy.
func containerExitDetail(ctx context.Context, conn *grpcclient.AgentConnection, appID string) string {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	stream, err := conn.ContainerService.ListContainers(cctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return ""
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			break
		}
		c := resp.GetContainer()
		if c == nil || !strings.EqualFold(c.GetAppName(), appID) {
			continue
		}
		// Anything that isn't running counts — a crash-looping app (WDY-1826)
		// reports CRASH_LOOPING, not STOPPED, and its exit detail is exactly
		// what a readiness failure needs to explain itself.
		if c.GetRunningState() != agentpb.AppRunningState_RUNNING {
			if s := terminationSummary(c.GetTerminationReason(), c.GetExitCode()); s != "" {
				return "container " + s
			}
		}
		break
	}
	return ""
}

// warnReadiness logs a readiness failure, appending why the container stopped
// when the agent recorded a reason — so a bare "timed out" isn't the only thing
// the user sees when a startup crash is the real cause (WDY-1819).
func warnReadiness(ctx context.Context, conn *grpcclient.AgentConnection, appID string, err error) {
	msg := err.Error()
	if d := containerExitDetail(ctx, conn, appID); d != "" {
		msg += " — " + d
	}
	cliLogln("Warning: %s", msg)
}

// deviceHasAllLayers reports whether the device's content store still holds
// every one of diffIDs — i.e. the actual image blobs, not just a container
// record or a registry tag. It is the content check that gates every push-skip
// (WDY-1824): the local fingerprint only proves the inputs are unchanged since
// we last pushed, never that the device still has what we pushed.
//
// It is deliberately fail-closed: an empty diffID list (we never recorded what
// was deployed, so we cannot verify it), an agent too old for QueryLayers
// (Unimplemented), any RPC error, or a single missing layer all return false so
// the caller falls back to a real build+push. Only a device that confirms every
// layer is present authorizes a skip.
func deviceHasAllLayers(ctx context.Context, conn *grpcclient.AgentConnection, diffIDs []string) bool {
	if len(diffIDs) == 0 {
		return false
	}
	present, ok := devicePresentLayers(ctx, conn, diffIDs)
	if !ok {
		return false
	}
	for _, id := range diffIDs {
		if !present[id] {
			return false
		}
	}
	return true
}

// devicePresentLayers performs one fail-closed layer-presence query and returns
// the confirmed set. Keeping the raw set available lets multi-service planners
// batch every candidate service into one RPC instead of paying one round trip
// per service. The bool is false for old agents and all other RPC failures.
func devicePresentLayers(ctx context.Context, conn *grpcclient.AgentConnection, diffIDs []string) (map[string]bool, bool) {
	if len(diffIDs) == 0 {
		return nil, false
	}
	resp, err := conn.ContainerService.QueryLayers(ctx, &agentpb.QueryLayersRequest{DiffIds: diffIDs})
	if err != nil {
		return nil, false
	}
	present := make(map[string]bool, len(resp.GetPresent()))
	for _, p := range resp.GetPresent() {
		present[p.GetDiffId()] = true
	}
	return present, true
}
