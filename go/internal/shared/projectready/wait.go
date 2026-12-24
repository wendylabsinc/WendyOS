package projectready

import (
	"context"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Progress describes the chosen host probe or fallback stability check.
type Progress struct {
	Address     string
	Limit       time.Duration
	HasProbe    bool
	AgentSocket bool
}

// WaitOptions controls a single check. A new start has a zero baseline.
// For an existing instance use its observed restart count. The optional
// attached-session callbacks keep replacement detection in sync with polls.
type WaitOptions struct {
	Timeout      time.Duration
	PollInterval time.Duration
	Baseline     uint32
	Progress     func(Progress)
	Ended        <-chan struct{}
	Observe      func(*agentpb.AppContainer)
	Foreign      func(*agentpb.AppContainer, bool) Verdict
}

// Wait checks the selected app after the agent confirms a successful start.
// A TCP or HTTP probe counts only when a fresh state poll also confirms
// the app is running. Without a host route, observe stability instead.
func (r Routes) Wait(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, opts WaitOptions) Outcome {
	checks := waitReadyChecks{
		appID:    appCfg.AppID,
		limit:    stabilityWindow,
		baseline: opts.Baseline,
		state: func(ctx context.Context) (*agentpb.AppContainer, error) {
			stateCtx, cancel := context.WithTimeout(ctx, StateTimeout)
			defer cancel()
			return Lookup(stateCtx, conn, appCfg.AppID)
		},
	}
	checks.ended, checks.foreign = opts.Ended, opts.Foreign
	if opts.Observe != nil {
		lookup := checks.state
		checks.state = func(ctx context.Context) (*agentpb.AppContainer, error) {
			c, err := lookup(ctx)
			if err == nil {
				opts.Observe(c)
			}
			return c, err
		}
	}
	if opts.Timeout > 0 && opts.Timeout < checks.limit {
		checks.limit = opts.Timeout
	}
	readiness := Readiness(appCfg)
	hasProbe := readiness != nil && readiness.TCPSocket != nil && readiness.TCPSocket.Port > 0
	// On the device, WENDY_AGENT_SOCKET connects through grpcclient.ConnectUnix,
	// which sets Host to "unix:<socket path>" (the MCP server's
	// directCommandTarget checks it the same way). That is no network address:
	// there is nothing to probe the app at and no device name to report.
	agentSocket := strings.HasPrefix(conn.Host, "unix:")
	var host, url string
	var probePort int
	hostOK := false
	if hasProbe && !agentSocket {
		host, probePort, url, hostOK = r.probeRoute(ctx, conn, appCfg, readiness.TCPSocket.Port)
	}
	var address string
	if hasProbe && hostOK {
		addr, probeOnce, closeProbe := r.AgentProbe(conn,
			host,
			probePort,
			CloudHTTPPort(conn, appCfg, readiness, host) != 0,
		)
		defer closeProbe()
		checks.limit = ProbeTimeout(readiness, opts.Timeout)
		checks.probe = func(ctx context.Context) bool { return probeOnce(ctx) == nil }
		address = addr
	}
	if opts.Progress != nil {
		opts.Progress(Progress{Address: address, Limit: checks.limit, AgentSocket: agentSocket, HasProbe: hasProbe})
	}
	interval := opts.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.NewTimer(checks.limit)
	defer deadline.Stop()
	checks.tick, checks.deadline = ticker.C, deadline.C

	out := awaitAppReady(ctx, checks)
	out.App = appCfg.AppID
	out.Device = Device(conn)
	if out.Status == StatusReady {
		out.URL = url
	}
	return out
}

// Device returns the agent hostname, or an empty string for local sockets.
func Device(conn *grpcclient.AgentConnection) string {
	if strings.HasPrefix(conn.Host, "unix:") {
		return ""
	}
	return conn.Host
}
