package commands

import (
	"context"
	"io"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
)

type detachedJSONRunKey struct{}

func detachedJSONRun(ctx context.Context) bool {
	value, _ := ctx.Value(detachedJSONRunKey{}).(bool)
	return value
}

func runProgressWriter(ctx context.Context) io.Writer {
	if writer, ok := ctx.Value(runProgressKey{}).(io.Writer); ok {
		return writer
	}
	if detachedJSONRun(ctx) {
		return os.Stderr
	}
	return os.Stdout
}

type detachedRunResult = projectready.Detached

var vmTCPPortMapping = projectready.VMPort

// The CLI provides its own VM inventory, network probes and environment
// expansion. Library callers have no access to terminal state.
func runRoutes() projectready.Routes {
	return projectready.Routes{
		VMName:       cliBuilder.UserVMForConnection,
		VMPort:       vmTCPPortMapping,
		LookupHost:   cliDial.LookupHost,
		LANReachable: lanAddressReachable,
		Dial:         cliDial.DeviceLinkDial,
		Getenv:       os.Getenv,
	}
}

// Only the ordinary CLI run command emits this result. Internal provisioning
// and fleet deploys retain their own output contracts. Resolving an endpoint
// does not probe readiness or execute any host-side postStart action.
func (o runOptions) reportDetachedRun(ctx context.Context, conn *grpcclient.AgentConnection, appID string, configs ...*appconfig.AppConfig) error {
	if !o.detachedOutput || o.deploy {
		return nil
	}
	result, cloudNoRoute := runRoutes().Started(ctx, conn, appID, func(err error) {
		cliNotice("App started, but its URL could not be determined: %v", err)
	}, configs...)
	if o.issueReceipt != nil {
		receipt, err := result.Receipt()
		if err != nil {
			return err
		}
		o.issueReceipt(receipt)
		return nil
	}
	if jsonOutput {
		return printJSON(result)
	}
	cliLogln("Readiness not checked (detached run).")
	for _, endpoint := range result.Endpoints {
		cliLogln("App URL (%s): %s", endpoint.App, endpoint.URL)
	}
	if cloudNoRoute {
		for _, hint := range detachedCloudTunnelHints(conn, configs) {
			cliLogln("%s", hint)
		}
	}
	return nil
}

// detachedCloudTunnelHints tells the developer how to open a detached app on
// a cloud device this machine has no route to. An attached run forwards the
// port itself (resolveHookRoute), but nothing would keep a tunnel open after
// a detached run exits, so it prints the `wendy cloud tunnel` command instead:
// one per device port, chosen like the attached run's (cloudAppTunnelPort).
func detachedCloudTunnelHints(conn *grpcclient.AgentConnection, configs []*appconfig.AppConfig) []string {
	seen := map[int]bool{}
	var hints []string
	for _, cfg := range configs {
		port := cloudAppTunnelPort(cfg)
		if port == 0 || seen[port] {
			continue
		}
		seen[port] = true
		hints = append(hints, manualCloudTunnelHint(conn, cfg, port))
	}
	return hints
}
func runDiagnosticWriter(ctx context.Context) io.Writer {
	if detachedJSONRun(ctx) {
		return runProgressWriter(ctx)
	}
	return os.Stderr
}

func runToolchainWriter(ctx context.Context) io.Writer {
	if detachedJSONRun(ctx) {
		return runProgressWriter(ctx)
	}
	return &dimWriter{}
}
