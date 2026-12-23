package mcp

import (
	"context"
	"fmt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/onboarding"
	"google.golang.org/grpc/status"
	"io"
	"io/fs"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// ConnectFunc connects to a wendy agent at the given address (host:port).
type ConnectFunc func(ctx context.Context, address string) (*grpcclient.AgentConnection, error)

// commandTarget is the public, credential-free connection information a local
// CLI child needs to reconnect to the same device independently of this session.
// A zero value means this transport cannot be recreated from CLI arguments.
type commandTarget struct {
	Device    string `json:"device"`
	Transport string `json:"transport"`
	CloudGRPC string `json:"cloud_grpc,omitempty"`
	BrokerURL string `json:"broker_url,omitempty"`
	Selector  string `json:"selector,omitempty"` // cloud identity, including tenant/org and asset
}

type mcpServer struct {
	localSkills, hostedSkills func() (*skillCatalog, error)
	resources                 fs.FS
	launch                    CommandLauncher

	cfg                  *config.Config
	profile              cloudProfile
	connectFn            ConnectFunc
	startupConnectFn     func(context.Context)
	cliUpdateCheckFn     func(context.Context)
	conn                 *grpcclient.AgentConnection
	connRevision         uint64
	runBorrowers         map[*grpcclient.AgentConnection]int
	connType             string
	commandTarget        commandTarget
	cloudTunnels         map[string]*mcpCloudTunnel
	tunnelsClosed        bool
	toolGroups           []string
	toolProfile          string
	discoverLANFn        func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error)
	meshDirectoryFn      func(context.Context) (sessionbroker.OperatorDirectory, error)
	usbSetupNoticeFn     func() string
	wifiSetupConnectFn   WiFiSetupConnectFunc
	mu                   sync.RWMutex
	proxyDiag            []proxyDiagEntry
	containerMCP         *containerMCPManager
	runCommandFn         func(context.Context, []string, commandTarget, int) (string, bool, error)
	runLogs              map[string]runLogRecord
	runLogOrder          []string
	updateAgentCommandFn func(context.Context, []string, commandTarget, int) (string, bool, error)
	agentUpdateMu        sync.Mutex
	installation         onboarding.Backend
	simulators           SimulatorBackend
	project              ProjectBackend
	loginMu              sync.Mutex   // guards login and loginStarter
	login                LoginSession // the latest auth_login session, pending or ended
	loginStarter         LoginStarter
	binding              *BindingPolicy // set by wendy cloud mcp; nil for the local stdio server
	relay                bool           // serving a hosted chat through the relay: the published manifest only
	relayProfile         *relayManifestProfile
	// The device certificate watch (device_certificate.go), guarded by mu.
	transientConnectErrFn func(error) bool
	renewLoginFn          func(context.Context, config.CertificateInfo) error
	certWatchRetrying     *grpcclient.AgentConnection // the connection whose failed reconnect is already noted
	certWatchRenewed      *grpcclient.AgentConnection // the connection whose login renewal has run
}

// Server is the wendy MCP server, named for callers that configure it before
// choosing a transport.
type Server = mcpServer

// SetStartupConnect configures the optional device connection attempted after
// the MCP stdio server starts accepting requests. Keeping this work off the
// protocol startup path prevents an offline startup device from delaying the
// initialize handshake until the MCP host times out.
func (s *mcpServer) SetStartupConnect(fn func(context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startupConnectFn = fn
}

// NewServer accepts the host's immutable bundle of docs and MCP skills.
// A nil bundle omits these resources, as for a tool-only manifest.
func NewServer(cfg *config.Config, connectFn ConnectFunc, resources fs.FS) *mcpServer {
	s := &mcpServer{
		resources:       resources,
		cfg:             cfg,
		connectFn:       connectFn,
		cloudTunnels:    make(map[string]*mcpCloudTunnel),
		discoverLANFn:   discovery.DiscoverLAN,
		meshDirectoryFn: sessionbroker.ReadOperatorDirectoryAutomatic,
	}
	if resources != nil {
		s.localSkills = sync.OnceValues(func() (*skillCatalog, error) { return buildSkillCatalogFromRoot(resources, "mcp-skills/wendy") })
		s.hostedSkills = sync.OnceValues(func() (*skillCatalog, error) {
			return buildSkillCatalogFromRoot(resources, "chatgpt-plugin/skills/wendy")
		})
	}
	return s
}

func (s *mcpServer) GetConn() *grpcclient.AgentConnection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn
}

// SetConn replaces the active connection, closing the previous one.
func (s *mcpServer) SetConn(conn *grpcclient.AgentConnection) {
	s.setConnection(conn, "direct", directCommandTarget(conn, ""))
}

// setConnection publishes the connection and all of its routing metadata in
// one update so callers never combine an old target with a new connection.
func (s *mcpServer) setConnection(conn *grpcclient.AgentConnection, connType string, target commandTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setConnectionLocked(conn, connType, target)
}

func (s *mcpServer) setConnectionLocked(conn *grpcclient.AgentConnection, connType string, target commandTarget) {
	if s.conn != nil && s.conn != conn && s.runBorrowers[s.conn] == 0 {
		_ = s.conn.Close()
	}
	s.conn = conn
	s.connType = connType
	s.commandTarget = target
	s.connRevision++
	if s.containerMCP != nil {
		s.containerMCP.invalidateLocked()
	}
	if conn == nil {
		s.connType = ""
		s.commandTarget = commandTarget{}
	}
}

func directCommandTarget(conn *grpcclient.AgentConnection, address string) commandTarget {
	if conn == nil || strings.HasPrefix(conn.Host, "unix:") {
		return commandTarget{}
	}
	if strings.HasPrefix(strings.ToLower(address), "cloud:") {
		// connectFn has resolved the identity. Preserve it instead of recording
		// the transient tunnel address, including the broker used by the CLI.
		u, err := url.Parse(address)
		if err != nil {
			return commandTarget{}
		}
		return commandTarget{Device: address, Selector: address, Transport: "cloud", CloudGRPC: u.Host, BrokerURL: os.Getenv("WENDY_BROKER_URL")}
	}
	if strings.HasPrefix(conn.DevicePinKey, "private-alias/") &&
		(address == "" || meshname.IsShortHostname(address) || address == conn.DevicePinKey) {
		return commandTarget{Device: conn.DevicePinKey, Transport: "direct"}
	}
	if meshname.IsShortHostname(address) {
		return commandTarget{Device: address, Transport: "direct"}
	}
	if conn.SimulatorName != "" {
		// The named alias retains the VM's identity when its forwarded port changes.
		address = "vm:" + conn.SimulatorName
	} else if address == "" {
		// Host alone loses custom ports; a prebuilt connection with no Addr
		// cannot safely be replayed by guessing a default endpoint.
		address = conn.Addr
	} else if _, _, err := net.SplitHostPort(address); err != nil {
		// `wendy run --device NAME` resolves a bare name differently (by device
		// ID, or as a same-named cloud device); replay the dialed host:port.
		address = withDefaultAgentPort(address)
	}
	if address == "" {
		return commandTarget{}
	}
	return commandTarget{Device: address, Transport: "direct"}
}

func (s *mcpServer) connectionSnapshot() (*grpcclient.AgentConnection, string, commandTarget) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn, s.connType, s.commandTarget
}

// SetLANDiscoverer replaces the function device_list (and any other LAN
// discovery tool) uses to collect LAN devices. New wires this to
// discovery.DiscoverLAN by default; the CLI's mcp serve command overrides it
// with the cache+probe collector (discovery.CollectLAN + the CLI's shared
// StreamOptions) so MCP clients get the same instant-discovery acceleration
// as the rest of the CLI. Tests can substitute a fixture the same way.
func (s *mcpServer) SetLANDiscoverer(fn func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discoverLANFn = fn
}

// SetUSBSetupNotice supplies the check device_list runs for a USB-C-tethered
// device this host can't reach yet because its link isn't configured (only
// Linux hosts need that setup). fn returns a message for the user, or "" when
// there is nothing to report. Without it, device_list never reports one.
func (s *mcpServer) SetUSBSetupNotice(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usbSetupNoticeFn = fn
}

// WiFiSetupConnectFunc opens a connection for one Wi-Fi tool call. unverified
// reports a plaintext setup connection to an unbound device that only
// self-reported NotProvisioned; nothing authenticated that peer.
type WiFiSetupConnectFunc func(ctx context.Context, device string) (conn *grpcclient.AgentConnection, unverified bool, err error)

// SetWiFiSetupConnect enables the Wi-Fi tools' device argument, which reaches
// a first-boot device that device_connect refuses for lack of an expected
// identity. The connection lasts one call and never becomes the session's.
func (s *mcpServer) SetWiFiSetupConnect(fn WiFiSetupConnectFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wifiSetupConnectFn = fn
}

// SetConnType records the transport type of the active connection ("direct" or "cloud").
func (s *mcpServer) SetConnType(t string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return
	}
	s.connType = t
	if s.commandTarget.Transport != t {
		// Legacy callers that only know the transport cannot reconstruct a
		// cloud target from its local tunnel address.
		s.commandTarget = commandTarget{}
	}
}

func (s *mcpServer) GetConnType() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connType
}

// ConnectTo connects to address and stores the result as the active connection.
func (s *mcpServer) ConnectTo(ctx context.Context, address string) error {
	if s.connectFn == nil {
		return fmt.Errorf("no connect function configured")
	}
	conn, err := s.connectFn(ctx, address)
	if err != nil {
		return err
	}
	target := directCommandTarget(conn, address)
	transport := "direct"
	if target.Transport != "" {
		transport = target.Transport
	}
	s.setConnection(conn, transport, target)
	return nil
}

// ConnectToOnStartup connects only if no explicit connection change occurred
// while the attempt was in flight. Once stdio is serving, a device_connect,
// cloud_connect, or device_disconnect request must take precedence over the
// automatic startup connection.
func (s *mcpServer) ConnectToOnStartup(ctx context.Context, address string) error {
	if s.connectFn == nil {
		return fmt.Errorf("no connect function configured")
	}

	s.mu.RLock()
	revision := s.connRevision
	alreadyConnected := s.conn != nil
	s.mu.RUnlock()
	if alreadyConnected {
		return nil
	}

	conn, err := s.connectFn(ctx, address)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return err
	}

	s.mu.Lock()
	if s.connRevision != revision || s.conn != nil {
		s.mu.Unlock()
		_ = conn.Close()
		return nil
	}
	target := directCommandTarget(conn, address)
	transport := "direct"
	if target.Transport != "" {
		transport = target.Transport
	}
	s.setConnectionLocked(conn, transport, target)
	s.mu.Unlock()
	return nil
}

func (s *mcpServer) newProtocolServer() (*server.MCPServer, error) {
	instructions := serverInstructions
	s.relayProfile = nil
	if s.relay {
		instructions = relayInstructions
		if policy := s.bindingPolicy(); policy != nil && policy.RelayManifest != nil {
			profile, err := prepareRelayManifest(policy.RelayManifest.Version)
			if err != nil {
				return nil, err
			}
			s.relayProfile = profile
		}
	}
	// Groups and profiles control discovery only. mcp-go's tool filters also
	// gate calls before middleware, bypassing our structured relay refusals
	// and binding audit log. Filter list responses instead; call authorization
	// stays in relayManifestMiddleware and bindingMiddleware below.
	hooks := &server.Hooks{}
	hooks.AddAfterListTools(func(ctx context.Context, _ any, _ *mcpgo.ListToolsRequest, result *mcpgo.ListToolsResult) {
		result.Tools = s.filterManifestTools(ctx, result.Tools)
	})
	srv := server.NewMCPServer("wendy", version.Version,
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(true, false),
		server.WithPromptCapabilities(false),
		server.WithInstructions(instructions),
		server.WithHooks(hooks),
	)
	srv.Use(s.relayManifestMiddleware, s.bindingMiddleware(srv))
	catalog, err := s.skillCatalog()
	if err != nil {
		return nil, fmt.Errorf("loading MCP skills: %w", err)
	}
	if err := registerSkillCatalog(srv, catalog); err != nil {
		return nil, err
	}
	s.registerToolGroups(srv)
	s.registerStatusTools(srv)
	s.registerAuthTools(srv)
	s.registerGuideResource(srv)
	s.registerDiagnosticsResource(srv)
	s.registerRunLogResource(srv)
	s.registerPrompts(srv)
	s.registerDeviceTools(srv)
	s.registerContainerTools(srv)
	s.registerTelemetryTools(srv)
	s.registerROS2Tools(srv)
	s.registerWiFiTools(srv)
	s.registerBluetoothTools(srv)
	s.registerHardwareTools(srv)
	s.registerCameraTools(srv)
	s.registerProvisioningTools(srv)
	s.registerOSTools(srv)
	s.registerInstallationTools(srv)
	s.registerSimulatorTools(srv)
	s.registerJobTools(srv)
	s.registerAppInspectTools(srv)
	s.registerDeviceMaintenanceTools(srv)
	s.registerProjectTools(srv)
	s.registerCloudTools(srv)
	applyToolTitles(srv)
	registerToolAnalytics(srv)
	// Analytics must wrap update notices so both events use the tool call's
	// attempt ID rather than the long-lived server's process attempt.
	srv.Use(s.cliUpdateMiddleware())
	return srv, nil
}

// ServeLocal starts the local protocol over caller-owned streams. The host
// owns signal handling and the lifetime of its standard streams.
func (s *mcpServer) ServeLocal(ctx context.Context, in io.Reader, out io.Writer) error {
	return s.serveStreams(ctx, in, out)
}

// Serve accepts streams from a relay transport limited by
// policy: the transport of `wendy cloud mcp`, where a relay binding carries
// the frames. It returns when ctx ends or in reaches EOF.
func (s *mcpServer) Serve(ctx context.Context, policy *BindingPolicy, in io.Reader, out io.Writer) error {
	if policy == nil {
		return fmt.Errorf("serving MCP for a web client needs a binding policy")
	}
	s.setBindingPolicy(policy)
	s.relay = true
	return s.serveStreams(ctx, in, out)
}

func (s *mcpServer) serveStreams(ctx context.Context, in io.Reader, out io.Writer) error {
	return s.run(ctx, func(srv *server.MCPServer) error {
		catalog, err := s.skillCatalog()
		if err != nil {
			return err
		}
		return serveStdioStreamsWithSkills(ctx, srv, in, out, catalog)
	})
}

func (s *mcpServer) run(ctx context.Context, serve func(*server.MCPServer) error) error {
	defer s.closeCloudTunnels()
	srv, err := s.newProtocolServer()
	if err != nil {
		return err
	}
	// A standalone stdio host may supply only in-process operations.
	if !s.relay && s.launch == nil && s.updateAgentCommandFn == nil {
		srv.DeleteTools("device_update_agent")
	}
	startupCtx, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	stopContainerMCP := s.startContainerMCP(startupCtx, srv)
	defer stopContainerMCP()
	go s.runStartupConnect(startupCtx)
	go s.runCLIUpdateChecks(startupCtx, time.Hour)
	go s.runDeviceCertificateWatch(startupCtx, deviceCertificateCheckInterval)

	return serve(srv)
}

func (s *mcpServer) runStartupConnect(ctx context.Context) {
	s.mu.RLock()
	connect := s.startupConnectFn
	s.mu.RUnlock()
	if connect == nil {
		return
	}

	connect(ctx)
}

func errNotConnected() *mcpgo.CallToolResult {
	return errResult(errCodeNotConnected, "no device connected — call device_list, then device_connect with a returned device selector")
}

// grpcErrString unwraps a gRPC status error into a human-readable string.
func grpcErrString(err error) string {
	if s, ok := status.FromError(err); ok {
		return s.Message()
	}
	return err.Error()
}

// stringParam extracts a string argument from an MCP tool request.
func stringParam(req mcpgo.CallToolRequest, name string) string {
	return req.GetString(name, "")
}

// intParam extracts an integer argument, falling back to defaultVal.
func intParam(req mcpgo.CallToolRequest, name string, defaultVal int) int {
	return req.GetInt(name, defaultVal)
}

// intParamAlias reads primary, falling back to alias, then defaultVal.
func intParamAlias(req mcpgo.CallToolRequest, primary, alias string, defaultVal int) int {
	// math.MinInt is a sentinel no realistic caller supplies; using it (rather
	// than an int-overflowing constant like -1<<62) keeps this portable across
	// 32- and 64-bit build targets.
	if v := req.GetInt(primary, math.MinInt); v != math.MinInt {
		return v
	}
	return req.GetInt(alias, defaultVal)
}

// sanitizeMCPPrefix converts an app name to a valid MCP tool name prefix
// by replacing non-alphanumeric characters with underscores.
func sanitizeMCPPrefix(appName string) string {
	b := make([]byte, len(appName))
	for i := range appName {
		c := appName[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b[i] = c
		} else {
			b[i] = '_'
		}
	}
	return string(b)
}
