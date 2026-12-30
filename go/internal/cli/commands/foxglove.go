package commands

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/foxglove"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

const foxgloveBridgePort = foxglove.BridgePort

// newFoxgloveCmd builds the `wendy device foxglove` command group.
func newFoxgloveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "foxglove",
		Short: "Bridge the device's ROS 2 graph to Foxglove Studio",
	}
	cmd.AddCommand(newFoxgloveServeCmd())
	return cmd
}

func newFoxgloveServeCmd() *cobra.Command {
	var (
		port    int
		domain  int
		app     string
		rmw     string
		distro  string
		iface   string
		builder string
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Deploy foxglove_bridge to the device and open a tunnel for Foxglove Studio",
		Long: `Generates a foxglove_bridge app and deploys it to the selected device.
Host networking lets it join the device's ROS 2 graph, including a robot's native
host ROS 2. It then forwards the bridge's WebSocket port to your machine.

Connect Foxglove Studio to the printed ws:// URL. For a robot whose ROS 2 uses a
non-default domain or RMW (e.g. a Unitree Go2 on CycloneDDS), pass --domain and
--rmw so the bridge matches it. The bridge exposes every topic, including hidden
ROS topics, in the selected domain. Its device-side WebSocket listens only on
loopback and is forwarded through the selected Wendy agent connection, over
LAN or cloud. Deployment and forwarding use the same device.

Domain selection matters: a robot's native ROS 2 is usually on domain 0, but a
Wendy-deployed ROS 2 app with no explicit "domainId" gets a stable domain derived
from its appId — essentially never 0. To bridge one of those, pass --app <appId>
and the matching domain is computed for you. With neither flag the bridge sits on
domain 0 and will show an empty graph if that is not where your nodes are.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			resolvedDomain, err := resolveFoxgloveDomain(domain, app, cmd.Flags().Changed("domain"))
			if err != nil {
				return err
			}
			return foxgloveServe(ctx, foxgloveServeOpts{
				localPort: port,
				domain:    resolvedDomain,
				rmw:       rmw,
				distro:    distro,
				device:    deviceFlag,
				iface:     iface,
				builder:   builder,
			})
		},
	}

	cmd.Flags().IntVar(&port, "port", foxgloveBridgePort, "Local port to forward foxglove_bridge to")
	cmd.Flags().IntVar(&domain, "domain", 0, "ROS_DOMAIN_ID the device's ROS 2 uses")
	cmd.Flags().StringVar(&app, "app", "", "appId of a Wendy-deployed ROS 2 app to bridge; derives its ROS_DOMAIN_ID")
	cmd.Flags().StringVar(&rmw, "rmw", "rmw_cyclonedds_cpp", "RMW implementation the device's ROS 2 uses")
	cmd.Flags().StringVar(&distro, "distro", "humble", "ROS 2 distro to build foxglove_bridge from")
	cmd.Flags().StringVar(&iface, "interface", "", "CycloneDDS network interface to use (for multi-interface devices)")
	cmd.Flags().StringVar(&builder, "builder", "", "Image builder to force: docker, apple-container, or buildkit")

	return cmd
}

type foxgloveServeOpts struct {
	localPort int
	domain    int
	rmw       string
	distro    string
	device    string // global --device; "" = WENDY_DEVICE or the picker
	iface     string // optional CycloneDDS network interface
	builder   string // optional image builder; "" = normal wendy run selection
}

// resolveFoxgloveDomain decides which ROS_DOMAIN_ID the bridge should join.
//
// `--domain` defaulted to 0, which is right for a robot's native ROS 2 but wrong
// for anything Wendy deployed: an app without an explicit domainId gets
// ROS2AutoDomainID(appID), a stable hash that is essentially never 0. So the
// no-flag invocation bridged an empty graph with nothing explaining why. Passing
// `--app <appId>` now derives the same domain the agent injected — it is a pure
// function of the appId, so no device round-trip is needed — and the bare default
// says out loud what it is doing.
func resolveFoxgloveDomain(domain int, appID string, domainSet bool) (int, error) {
	switch {
	case domainSet && appID != "":
		derived := appconfig.ROS2AutoDomainID(appID)
		if derived != domain {
			return 0, fmt.Errorf("--domain %d conflicts with --app %q, whose ROS_DOMAIN_ID is %d; pass only one",
				domain, appID, derived)
		}
		return domain, nil
	case appID != "":
		derived := appconfig.ROS2AutoDomainID(appID)
		cliLogln("Using ROS_DOMAIN_ID=%d, derived from appId %q.", derived, appID)
		return derived, nil
	case domainSet:
		return domain, nil
	default:
		cliLogln("No --domain or --app given: using ROS_DOMAIN_ID=0 (a robot's native ROS 2). " +
			"Wendy-deployed ROS 2 apps get a domain derived from their appId, so if you " +
			"meant to bridge one of those, re-run with --app <appId>.")
		return 0, nil
	}
}

// Resolve once so deployment and forwarding share the same device and transport.
var resolveFoxgloveTarget = func(ctx context.Context, device string) (*SelectedDevice, error) {
	return resolveWithCloudFallback(ctx, device, SelectDevice(device), ExcludeProviders("local", "docker"))
}

var deployFoxgloveApp = func(ctx context.Context, conn *grpcclient.AgentConnection, dir string, cfg *appconfig.AppConfig, builder string) error {
	return runWithAgent(ctx, conn, dir, cfg, runOptions{detach: true, builder: builder})
}

func (opts foxgloveServeOpts) options() foxglove.Options {
	return foxglove.Options{LocalPort: opts.localPort, Domain: opts.domain, RMW: opts.rmw, Distro: opts.distro, Interface: opts.iface}
}

func foxgloveServe(ctx context.Context, opts foxgloveServeOpts) error {
	if _, err := normalizeImageBuilder(opts.builder); err != nil {
		return err
	}
	host := foxglove.Host{
		Resolve: func(ctx context.Context) (*grpcclient.AgentConnection, func(), error) {
			target, err := resolveFoxgloveTarget(ctx, opts.device)
			if err != nil {
				return nil, nil, err
			}
			return target.Agent, target.Close, nil
		},
		Deploy: func(ctx context.Context, conn *grpcclient.AgentConnection, dir string, cfg *appconfig.AppConfig) error {
			cliLogln("Deploying foxglove_bridge to the device...")
			return deployFoxgloveApp(ctx, conn, dir, cfg, opts.builder)
		},
		ReplacingLegacy: func() {
			cliNotice("Replacing a foxglove_bridge deployment from an older CLI; the old bridge must stop before its single-container replacement can bind port %d.", foxgloveBridgePort)
		},
		Ready: func() {
			cliSuccess("foxglove_bridge ready. Connect Foxglove Studio to ws://localhost:%d", opts.localPort)
			cliLogln("Press Ctrl+C to stop forwarding. The bridge app will keep running.")
		},
		ConnectionFailed: func(err error) { cliLogln("Foxglove connection failed: %v", err) },
	}
	return host.Serve(ctx, opts.options())
}
