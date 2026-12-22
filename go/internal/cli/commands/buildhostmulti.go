package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

// buildServicesRemote is buildServicesParallelWithContent with the build host
// doing the building: each selected service is built on `host` and delivered
// by that host straight into the target device, under exactly the
// localhost:<port>/<app>-<service>:latest reference runMultiServiceWithAgent
// then creates the container from.
//
// It exists because the projects with the most to gain from a remote build are
// the ones that were excluded from it (WDY-3120): a multi-service CUDA app for
// a Jetson is minutes of local build per service, which is precisely the cost
// --build-host removes. Nothing about a service is special to a builder — a
// service is a build context plus a Dockerfile, the same thing the
// single-service remote path already sends — so the only work here is to send
// N of them and name each one's destination repository.
//
// The service scheduling, progress UI, per-service failure reporting and
// --keep-going semantics are buildServicesParallelCore's, unchanged: this
// supplies a different serviceBuildFn and nothing else. --service X therefore
// narrows a remote build exactly as it narrows a local one, because the subset
// is resolved before either is reached.
//
// It returns no prepared content. A remote build reports an image digest, not
// the uncompressed layer identities QueryLayers verifies, so there is nothing
// that could authorize a later push-skip. The caller therefore ignores
// persistent skips on this path and invalidates the preceding fingerprint after
// each remote build attempt. Watch-mode preservation remains separate: a
// service already confirmed unchanged and running during this watch session
// does not invoke this function's build callback at all.
func buildServicesRemote(
	ctx context.Context,
	conn *grpcclient.AgentConnection,
	host, cwd string,
	appCfg *appconfig.AppConfig,
	services map[string]*appconfig.ServiceConfig,
	platform string,
	buildArgs map[string]string,
	chunking string,
	skip map[string]bool,
	dockerfiles map[string]string,
	maxConcurrency int,
	quietBuild bool,
	sfOpts ...stagefile.Option,
) (map[string]error, error) {
	if err := assertNoLocalBuilderNeeded(host); err != nil {
		return nil, err
	}

	session, err := remotehost.OpenServices(ctx, conn, remotehost.Options{
		Host: host, AppID: appCfg.AppID, Platform: platform, Args: buildArgs, Chunking: chunking,
		Connect: connectBuildHost, Notify: reportBuildNotice, Classify: classifyRemoteBuildError,
	})
	if err != nil {
		return nil, err
	}
	defer session.Close()
	gpuArch := serviceGPUArch(ctx, cwd, services, conn)
	if !quietBuild {
		cliLogln("Building %d service(s) on %s for %s...", len(services), tui.Value(host), tui.Value(platform))
	}
	return buildServicesParallelCore(ctx, session.Build, cwd, appCfg.AppID, services, gpuArch, skip, dockerfiles, maxConcurrency, quietBuild, sfOpts...)
}
