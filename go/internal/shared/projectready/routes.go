package projectready

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Routes holds the host capabilities used to select endpoints and probe
// apps. Start with HostRoutes before overriding individual operations.
type Routes struct {
	VMName       func(*grpcclient.AgentConnection) (string, error)
	VMPort       func(context.Context, string, int) (int, error)
	LookupHost   func(context.Context, string) ([]string, error)
	LANReachable func(context.Context, string) bool
	Dial         func(context.Context, string) (net.Conn, error)
	// Getenv is optional. Only interactive hook execution should opt in.
	Getenv func(string) string
}

// HostRoutes resolves local, VM, VPN and operator mesh routes without
// launching a browser, running hooks or reading arbitrary environment keys.
func HostRoutes() Routes {
	return Routes{
		VMName: func(conn *grpcclient.AgentConnection) (string, error) {
			return vm.MatchAgentEndpoint(conn.SimulatorName, conn.Addr, conn.Reconnect != nil, pintarget.Statuses)
		},
		VMPort:     VMPort,
		LookupHost: net.DefaultResolver.LookupHost,
		LANReachable: func(ctx context.Context, host string) bool {
			return LANReachable(ctx, host, []int{vm.DefaultAgentPort + 1, vm.DefaultAgentPort})
		},
		Dial: linklocal.Dial,
	}
}

// LANProbeTimeout bounds the single reachability check for cloud LAN fallback.
const LANProbeTimeout = 1500 * time.Millisecond

// LANReachable requires a successful connection to a device agent port.
func LANReachable(ctx context.Context, host string, ports []int) bool {
	return linklocal.AnyPortAnswers(ctx, func(port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }, ports, LANProbeTimeout)
}

// VMPort returns the active host listener for a VM guest port.
func VMPort(ctx context.Context, name string, port int) (int, error) {
	s, err := vm.NewStore()
	if err != nil {
		return 0, err
	}
	return s.TCPPortMapping(ctx, name, port)
}

// ReachableAddress returns an agent-reported IP and a matching app URL,
// or two empty strings when the device cannot be queried or has no URL.
func (r Routes) ReachableAddress(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig) (ip, url string) {
	ip = r.reportedIP(ctx, conn, appCfg)
	url = r.URLForHost(appCfg, ip)
	if url == "" {
		return "", ""
	}
	return ip, url
}

// reportedIP asks the agent for a candidate address only when the app
// has a URL or port worth surfacing. Keeping this guard here preserves the
// hook-less cloud fast path: it must not issue an otherwise pointless RPC.
func (r Routes) reportedIP(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig) string {
	var hookURL string
	if appCfg.Hooks != nil && appCfg.Hooks.PostStart != nil {
		hookURL = appCfg.Hooks.PostStart.OpenURL
	}
	readiness := Readiness(appCfg)
	_, hasHTTPPort := HTTPPort(appCfg.Entitlements)
	hasPort := hasHTTPPort || (readiness != nil && readiness.TCPSocket != nil && readiness.TCPSocket.Port != 0)
	if hookURL == "" && !hasPort {
		return ""
	}

	if conn.AgentService == nil {
		if _, ok := conn.CachedAgentVersion(); !ok {
			return ""
		}
	}
	resp, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		return ""
	}
	ip := BestIP(resp.GetNetworkInterfaces())
	if name, err := r.VMName(conn); err == nil && name != "" {
		ip = "127.0.0.1"
	}
	return ip
}

// URLForHost builds the app URL for a host already selected by the
// lifecycle routing logic, or "" when there is nothing to show. That host may
// be an agent-reported IP or the stable mesh name exposed by the desktop VPN.
func (r Routes) URLForHost(appCfg *appconfig.AppConfig, host string) string {
	if host == "" {
		return ""
	}
	var hookURL string
	if appCfg.Hooks != nil && appCfg.Hooks.PostStart != nil {
		hookURL = appCfg.Hooks.PostStart.OpenURL
	}
	readiness := Readiness(appCfg)
	httpPort, _ := HTTPPort(appCfg.Entitlements)
	return r.ReachableURL(hookURL, appCfg.AppID, appCfg.ServiceName, host, httpPort, readiness)
}

var meshServicePrefix = netip.MustParsePrefix("10.99.0.0/16")

// ActiveMeshHost returns conn.MeshHost only when the operating-system resolver
// maps it into Wendy's mesh service CIDR. The desktop VPN owns that DNS answer,
// so this distinguishes an active VPN from a merely known cloud asset without
// coupling the CLI to macOS or to the desktop app's process state.
func (r Routes) ActiveMeshHost(ctx context.Context, conn *grpcclient.AgentConnection) string {
	if conn.MeshHost == "" {
		return ""
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	addrs, err := r.LookupHost(lookupCtx, conn.MeshHost)
	if err != nil {
		return ""
	}
	for _, raw := range addrs {
		addr, err := netip.ParseAddr(raw)
		if err == nil && meshServicePrefix.Contains(addr.Unmap()) {
			return conn.MeshHost
		}
	}
	return ""
}

// IsCloud distinguishes Cloud's retained tunnel from an operator
// mesh context. Both supply reconnect callbacks; only the latter carries its
// separately selected typed mesh device.
func IsCloud(conn *grpcclient.AgentConnection) bool {
	return conn != nil && conn.Reconnect != nil && !conn.OperatorMeshTarget.IsValid()
}

// probeRoute resolves a simulator's live forward before dialing. A stale VM
// or missing forward permits only the stability check. The browser may use
// another guest port, so its mapping is independent of the probe.
func (r Routes) probeRoute(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, guestPort int) (string, int, string, bool) {
	name, err := r.VMName(conn)
	if err != nil {
		return "", 0, "", false
	}
	if name == "" {
		host, url, ok := r.AppAddress(ctx, conn, cfg)
		return host, guestPort, url, ok
	}
	port, err := r.VMPort(ctx, name, guestPort)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, "", false
	}
	const host = "127.0.0.1"
	url, _ := r.mappedVMAppURL(ctx, name, r.URLForHost(cfg, host))
	return host, port, url, true
}

// AppAddress selects the host for readiness and an optional URL for
// presentation. An authenticated userspace stream has no browser URL.
// Prefer a live VPN name. A cloud device's reported LAN IP is useful only
// if a connection to its agent succeeds. For direct LAN devices, prefer
// the reported stable IP over a temporary IPv6 address.
func (r Routes) AppAddress(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig) (host, url string, ok bool) {
	if conn != nil && conn.OperatorMeshTarget.IsValid() && conn.AppDialer != nil {
		// A userspace address is not a host-browser route; the attached hook
		// obtains its own loopback viewer instead of printing a false URL.
		return conn.OperatorMeshTarget.MeshAddress().String(), "", true
	}
	if meshHost := r.ActiveMeshHost(ctx, conn); meshHost != "" {
		return meshHost, r.URLForHost(appCfg, meshHost), true
	}
	ip, url := r.ReachableAddress(ctx, conn, appCfg)
	if IsCloud(conn) {
		if ip == "" || !r.LANReachable(ctx, ip) {
			return "", "", false
		}
		return ip, url, true
	}
	if ip != "" && isIPv6Literal(conn.Host) {
		return ip, url, true
	}
	return conn.Host, url, true
}
