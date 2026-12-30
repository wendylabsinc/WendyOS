package projectports

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/mcudeploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Conflict identifies the app already serving a requested port.
type Conflict struct {
	Holder string
	Port   int
}

func (e *Conflict) Error() string {
	return fmt.Sprintf("port %d on the device is already used by app %s", e.Port, e.Holder)
}

// PreflightHostPorts stops a deploy before the build when another app already
// serves this app's port on the device. It only refuses what it can confirm
// from here; the agent's own check at start decides the rest.
func (p Policy) PreflightHostPorts(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if appCfg == nil || conn == nil || conn.ContainerService == nil || !usesHostNetwork(appCfg.Entitlements) {
		return nil
	}
	// Flashing this app's sketch stops the app whose sketch is on the chip, so
	// that app's port is free by the time this one starts.
	replaced := ""
	if _, cached := conn.CachedAgentVersion(); appCfg.MCU != nil && (cached || conn.AgentService != nil) {
		if v, err := projectcheck.AgentVersion(ctx, conn); err == nil {
			replaced = mcudeploy.SketchOwner(v)
		}
	}
	for _, e := range appCfg.Entitlements {
		if (e.Type != appconfig.EntitlementHTTP && e.Type != appconfig.EntitlementMCP) || e.Port <= 0 {
			continue
		}
		// A running version of this app serves the port itself: a redeploy.
		if p.listens(ctx, conn, appCfg.AppID, e.Port) {
			continue
		}
		holders := p.holders(ctx, conn, appCfg.AppID, e.Port)
		if len(holders) == 0 || slices.Contains(holders, replaced) {
			continue
		}
		holder := holders[0]
		answers, checked := p.answers(ctx, conn, appCfg, e.Port)
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case answers:
			return &Conflict{Holder: holder, Port: e.Port}
		case !checked && p.Notice != nil:
			p.Notice(holder, e.Port)
		}
	}
	return ctx.Err()
}

func usesHostNetwork(ents []appconfig.Entitlement) bool {
	for _, e := range ents {
		if e.Type == appconfig.EntitlementNetwork && (e.Mode == "host" || e.Mode == "host-admin" || e.Mode == "") {
			return true
		}
	}
	return false
}

// DevicePortListening asks the agent, over conn's existing gRPC connection
// and so without a relay, whether appID's processes hold a TCP socket
// listening on port. GetContainerPorts reads the app's own sockets on the
// device; it backs the ports panel of `wendy device top`. nil when conn
// cannot ask.
func DevicePortListening(conn *grpcclient.AgentConnection, appID string, port int) func(context.Context) (bool, error) {
	if conn == nil || conn.ContainerService == nil || appID == "" {
		return nil
	}
	return func(ctx context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp, err := conn.ContainerService.GetContainerPorts(ctx, &agentpb.GetContainerPortsRequest{AppName: appID})
		if err != nil {
			return false, err
		}
		for _, p := range resp.GetPorts() {
			if strings.HasPrefix(p.GetProtocol(), "tcp") && int(p.GetPort()) == port {
				return true, nil
			}
		}
		return false, nil
	}
}

func (p Policy) listens(ctx context.Context, conn *grpcclient.AgentConnection, appID string, port int) bool {
	if p.Listens != nil {
		return p.Listens(ctx, conn, appID, port)
	}
	listens := DevicePortListening(conn, appID, port)
	if listens == nil {
		return false
	}
	ok, _ := listens(ctx)
	return ok
}

// holders names the other running apps that listen on the port.
func (p Policy) holders(ctx context.Context, conn *grpcclient.AgentConnection, self string, port int) []string {
	if p.Holders != nil {
		return p.Holders(ctx, conn, self, port)
	}
	checkCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := conn.ContainerService.ListContainers(checkCtx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil
	}
	var holders []string
	for {
		resp, err := stream.Recv()
		if err != nil {
			return holders
		}
		c := resp.GetContainer()
		if c == nil || c.GetAppName() == self || c.GetRunningState() != agentpb.AppRunningState_RUNNING {
			continue
		}
		if p.listens(ctx, conn, c.GetAppName(), port) {
			holders = append(holders, c.GetAppName())
		}
	}
}

// Probe only the selected target's network. A host-side listener on the same
// port as a VM service need not belong to that guest.
func (p Policy) answers(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, port int) (answers, checked bool) {
	if p.Answers != nil {
		return p.Answers(ctx, conn, cfg, port)
	}
	routes := projectready.HostRoutes()
	host := "127.0.0.1"
	name, err := p.vmName(conn)
	if err != nil {
		return false, false
	}
	if name != "" {
		store, err := p.store()
		if err != nil {
			return false, false
		}
		mapped, err := store.TCPPortMapping(ctx, name, port)
		if err != nil || mapped <= 0 {
			return false, false
		}
		port = mapped
	} else {
		var ok bool
		host, _, ok = routes.AppAddress(ctx, conn, cfg)
		if !ok || host == "" {
			return false, false
		}
	}
	_, probe, closeProbe := routes.AgentProbe(conn, host, port, false)
	defer closeProbe()
	return probe(ctx) == nil, true
}
