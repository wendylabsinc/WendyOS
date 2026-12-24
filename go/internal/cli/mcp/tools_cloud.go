package mcp

import (
	"context"
	"crypto"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

type mcpCloudTunnel struct {
	info       cloudTunnelInfo
	closeOnce  sync.Once
	closeErr   error
	cancel     context.CancelFunc
	listener   net.Listener
	udpConn    *net.UDPConn
	session    interface{ close() }
	brokerConn *grpc.ClientConn
	brokerURL  string
	agent      *grpcclient.AgentConnection // management channel for the TCP feature probe
}

func (t *mcpCloudTunnel) Close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		if t.cancel != nil {
			t.cancel()
		}
		var errs []error
		if t.listener != nil {
			errs = append(errs, t.listener.Close())
		}
		if t.udpConn != nil {
			errs = append(errs, t.udpConn.Close())
		}
		if t.session != nil {
			t.session.close()
		}
		if t.brokerConn != nil {
			errs = append(errs, t.brokerConn.Close())
		}
		if t.agent != nil {
			errs = append(errs, t.agent.Close())
		}
		for _, err := range errs {
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.closeErr = errors.Join(t.closeErr, err)
			}
		}
	})
	return t.closeErr
}

func (s *mcpServer) registerCloudTools(srv *server.MCPServer) {
	discoverOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("List enrolled cloud devices for the selected Wendy Cloud auth session"),
		mcpgo.WithString("cloud_grpc",
			mcpgo.Description("Cloud gRPC endpoint to use, e.g. cloud.wendy.dev:443 (optional when a default session is set via 'wendy auth use')"),
		),
		mcpgo.WithBoolean("online_only",
			mcpgo.Description("Only list devices with active tunnel broker presence (default true)"),
		),
		mcpgo.WithString("filter",
			mcpgo.Description("Optional cloud-side asset filter"),
		),
		mcpgo.WithNumber("max_bytes", mcpgo.Description("Maximum output size in bytes before the result is truncated (default 100000)")),
	}
	discoverOpts = append(discoverOpts, readOnly()...)
	discoverOpts = append(discoverOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("cloud_discover", discoverOpts...), s.handleCloudDiscover)

	connectOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Connect the MCP session to a cloud-enrolled device through the Wendy Cloud tunnel"),
		mcpgo.WithString("device_name",
			mcpgo.Description("Device name; optional only when exactly one cloud device is available"),
		),
		mcpgo.WithString("cloud_grpc",
			mcpgo.Description("Cloud gRPC endpoint to use, e.g. cloud.wendy.dev:443 (optional when a default session is set via 'wendy auth use')"),
		),
		mcpgo.WithString("broker_url",
			mcpgo.Description("Tunnel broker host:port (default: cloud :443 endpoint, otherwise <cloud-host>:50052)"),
		),
	}
	connectOpts = append(connectOpts, mutating()...)
	connectOpts = append(connectOpts, idempotent()...)
	connectOpts = append(connectOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("cloud_connect", connectOpts...), s.handleCloudConnect)

	enrollOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Enroll the connected device using your current cloud login. Use provisioning_start only with an externally supplied enrollment token."),
		mcpgo.WithString("name",
			mcpgo.Required(),
			mcpgo.Description("Name to assign to the device in Wendy Cloud"),
		),
		mcpgo.WithString("cloud_grpc",
			mcpgo.Description("Cloud gRPC endpoint to use, e.g. cloud.wendy.dev:443 (optional when a default session is set via 'wendy auth use')"),
		),
	}
	enrollOpts = append(enrollOpts, mutating()...)
	enrollOpts = append(enrollOpts, idempotent()...)
	enrollOpts = append(enrollOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("cloud_enroll_device", enrollOpts...), s.handleCloudEnrollDevice)

	tunnelOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Forward a local TCP or UDP port to a port on a cloud-enrolled device"),
		mcpgo.WithInteger("local_port",
			mcpgo.Required(),
			mcpgo.Min(1), mcpgo.Max(65535),
			mcpgo.Description("Local loopback port to listen on"),
		),
		mcpgo.WithInteger("remote_port",
			mcpgo.Min(1), mcpgo.Max(65535),
			mcpgo.Description("Remote device port; defaults to local_port"),
		),
		mcpgo.WithString("protocol",
			mcpgo.Enum("tcp", "udp"),
			mcpgo.Description("Transport protocol to forward: tcp or udp (default tcp)"),
		),
		mcpgo.WithString("device_name",
			mcpgo.Description("Device name; optional only when exactly one cloud device is available"),
		),
		mcpgo.WithString("cloud_grpc",
			mcpgo.Description("Cloud gRPC endpoint to use, e.g. cloud.wendy.dev:443 (optional when a default session is set via 'wendy auth use')"),
		),
		mcpgo.WithString("broker_url",
			mcpgo.Description("Tunnel broker host:port (default: cloud :443 endpoint, otherwise <cloud-host>:50052)"),
		),
	}
	tunnelOpts = append(tunnelOpts, mutating()...)
	tunnelOpts = append(tunnelOpts, idempotent()...)
	tunnelOpts = append(tunnelOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("cloud_tunnel", tunnelOpts...), s.handleCloudTunnel)
	s.registerCloudTunnelManagementTools(srv)

	pingOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Ping a cloud-enrolled device through the Wendy Cloud tunnel broker using an echo request/reply over the datagram session (no ICMP sockets or privileges required)"),
		mcpgo.WithString("device_name",
			mcpgo.Required(),
			mcpgo.Description("Device name"),
		),
		mcpgo.WithNumber("count",
			mcpgo.Description("Number of echoes to send (default 4, max 20)"),
		),
		mcpgo.WithString("cloud_grpc",
			mcpgo.Description("Cloud gRPC endpoint to use, e.g. cloud.wendy.dev:443 (optional when a default session is set via 'wendy auth use')"),
		),
		mcpgo.WithString("broker_url",
			mcpgo.Description("Tunnel broker host:port (default: cloud :443 endpoint, otherwise <cloud-host>:50052)"),
		),
	}
	pingOpts = append(pingOpts, readOnly()...)
	pingOpts = append(pingOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("cloud_ping", pingOpts...), s.handleCloudPing)

	runOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Build and deploy a local project to the explicit or connected target. Returns a compact deployment result. wait_ready checks configured TCP readiness or process stability, not application behavior. Set include_output for build logs."),
		mcpgo.WithString("project_path", mcpgo.Required(), mcpgo.Description("Project directory to build and deploy")),
		mcpgo.WithString("device", mcpgo.Description("device selector from device_list (host:port, vm:NAME, or a cloud:// selector); omit to reuse the connection")),
		mcpgo.WithString("build_type", mcpgo.Enum("docker", "compose", "swift", "python"), mcpgo.Description("Build system; omit for automatic detection")),
		mcpgo.WithString("product", mcpgo.Description("Swift package product")),
		mcpgo.WithString("service", mcpgo.Description("Build and deploy the named service and its dependencies")),
		mcpgo.WithBoolean("debug", mcpgo.Description("Start under a debugger")),
		mcpgo.WithBoolean("start", mcpgo.DefaultBool(true), mcpgo.Description("Start after deployment; false only creates the container")),
		mcpgo.WithBoolean("wait_ready", mcpgo.Description("Wait for configured TCP readiness or process stability on WendyOS targets. Omitted: true when starting, except where run cannot wait (local Docker/Podman, device_name deploys, and Compose, multi-service, Xcode, native-command, host-built Swift or build-host projects); false for create-only requests. Set false to skip readiness.")),
		mcpgo.WithInteger("readiness_timeout_seconds", mcpgo.Min(1), mcpgo.Max(3600), mcpgo.Description("Readiness deadline within timeout_seconds; requires wait_ready")),
		mcpgo.WithBoolean("include_output", mcpgo.Description("Include the bounded build-log tail on success; failures always include it. Omitted: false.")),
		mcpgo.WithInteger("timeout_seconds", mcpgo.Min(1), mcpgo.Max(3600), mcpgo.DefaultNumber(300), mcpgo.Description("Command timeout")),
		mcpgo.WithInteger("max_bytes", mcpgo.Min(1), mcpgo.Max(1000000), mcpgo.DefaultNumber(16384), mcpgo.Description("Build-log tail byte limit")),
	}
	runOpts = append(runOpts, destructive()...)
	runOpts = append(runOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("run", runOpts...), s.handleRun)
}

func (s *mcpServer) handleCloudDiscover(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	auth, err := s.cloudAuthEntry(stringParam(req, "cloud_grpc"))
	if err != nil {
		return cloudErrResult(err), nil
	}
	filter := stringParam(req, "filter")
	onlineOnly := req.GetBool("online_only", true)
	out, err := discoverCloudDevices(ctx, auth, filter, onlineOnly)
	if err != nil {
		return cloudErrResult(err), nil
	}
	s.minimizeCloudRows(out)
	return okListBounded("devices", out, intParam(req, "max_bytes", 100000)), nil
}

func discoverCloudDevices(ctx context.Context, auth *config.AuthConfig, filter string, onlineOnly bool) ([]map[string]any, error) {
	// A v2 (UUID-identity) session must use the v2 AssetService — the v1 arm
	// sends cert.OrganizationID (0 for these sessions) and silently returns an
	// empty roster (WDY-3146). Legacy sessions keep the v1 arm.
	var out []map[string]any
	if len(auth.Certificates) > 0 && auth.Certificates[0].TenantUUID() != "" {
		assets, err := mcpListCloudAssetsV2(ctx, auth, filter, onlineOnly)
		if err != nil {
			return nil, err
		}
		out = make([]map[string]any, 0, len(assets))
		for _, a := range assets {
			entry := cloudAssetV2ToMap(a)
			entry["device"] = cloudCommandTarget(auth, mcpCloudDevice{name: a.GetName(), key: a.GetId(), isV2: true}, "").Selector
			out = append(out, entry)
		}
	} else {
		assets, err := mcpListCloudAssets(ctx, auth, filter, onlineOnly)
		if err != nil {
			return nil, err
		}
		out = make([]map[string]any, 0, len(assets))
		for _, a := range assets {
			entry := cloudAssetToMap(a)
			entry["device"] = cloudCommandTarget(auth, mcpCloudDevice{name: a.GetName(), legacyID: a.GetId()}, "").Selector
			out = append(out, entry)
		}
	}
	return out, nil
}

// minimizeCloudRows drops ids a hosted chat does not need: the device
// selector already carries them (store policy: response minimization).
func (s *mcpServer) minimizeCloudRows(rows []map[string]any) {
	if !s.relay {
		return
	}
	for _, row := range rows {
		for _, k := range []string{"id", "device_id", "organization_id", "created_at_unix_ns"} {
			delete(row, k)
		}
	}
}

func (s *mcpServer) handleCloudConnect(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn, device, target, err := s.connectToCloudAgent(ctx, stringParam(req, "cloud_grpc"), stringParam(req, "device_name"), stringParam(req, "broker_url"))
	if err != nil {
		return cloudErrResult(err), nil
	}
	s.setConnection(conn, "cloud", target)
	return okText(fmt.Sprintf("connected to %s via cloud", device.GetName())), nil
}

func (s *mcpServer) handleCloudEnrollDevice(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn := s.GetConn()
	if conn == nil {
		return errNotConnected(), nil
	}
	name := stringParam(req, "name")
	if name == "" {
		return errResult(errCodeInvalidArgument, "name is required"), nil
	}
	auth, err := s.cloudAuthEntry(stringParam(req, "cloud_grpc"))
	if err != nil {
		return cloudErrResult(err), nil
	}

	if err := cloudenroll.CheckAgentEnrollment(ctx, conn.Conn); err != nil {
		return cloudErrResult(err), nil
	}
	if err := cloudenroll.RequireClosedDeviceOwner(ctx, conn.Conn); err != nil {
		return cloudErrResult(err), nil
	}

	// Same EAB path as the CLI: mint device_id, operator-sign the enrollment
	// request, EnrollDevice -> EAB, then have the connected agent ACME-enroll.
	deviceID := uuid.NewString()
	cfg, err := cloudenroll.EnrollmentConfig(auth, deviceID, "")
	if err != nil {
		return cloudErrResult(err), nil
	}
	if err := checkDeviceInternet(ctx, conn.Conn, cfg.DirectoryURL); err != nil {
		return cloudErrResult(err), nil
	}
	cloudConn, err := mcpDialCloudGRPC(auth)
	if err != nil {
		return cloudErrResult(err), nil
	}
	defer cloudConn.Close()
	tokenCtx, err := mcpCloudContext(ctx, auth)
	if err != nil {
		return cloudErrResult(err), nil
	}
	hw, hwErr := cloudenroll.ReadHardware(ctx, conn.Conn)
	cfg, assetID, err := cloudenroll.MintEAB(tokenCtx, cloudConn, auth, cfg, name, hw)
	if err != nil {
		return enrollMintErrResult(name, err), nil
	}

	resp, err := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn).StartACMEProvisioning(ctx, &agentpbv2.StartACMEProvisioningRequest{
		CloudHost: auth.CloudGRPC, DirectoryUrl: cfg.DirectoryURL, DeviceId: cfg.DeviceID,
		EabKeyId: cfg.EABKeyID, EabHmacKey: cfg.EABHMACKey,
	})
	if err != nil {
		if cloudenroll.ReleaseFailedEnrollment(ctx, conn.Conn, tokenCtx, cloudConn, auth, assetID) == nil {
			return errResultf(codeFromGRPC(err),
				"device PKI enrollment failed: %s. Cloud's reservation for this device was released, so its name can be used again.", grpcErrString(err)), nil
		}
		return reservedEnrollmentFailure(assetID, err), nil
	}
	out := map[string]any{
		"asset_id":      assetID,
		"device_id":     cfg.DeviceID,
		"principal_uri": resp.GetPrincipalUri(),
		"cloud_host":    auth.CloudGRPC,
	}
	if hwErr != nil {
		out["hardware_warning"] = hwErr.Error()
	}
	return okResult(out), nil
}

// checkDeviceInternet is cloudenroll.CheckDeviceInternet; a variable so a test
// can refuse without a device that reports its network.
var checkDeviceInternet = cloudenroll.CheckDeviceInternet

// reservedEnrollmentFailure reports a device that failed PKI enrollment after
// Cloud reserved its asset, when cloudenroll.ReleaseFailedEnrollment could not
// release the reservation. A retry under the same name is refused as taken
// until the asset is removed. No MCP tool removes one, so the CLI command is
// named.
func reservedEnrollmentFailure(assetID string, err error) *mcpgo.CallToolResult {
	return errResultf(codeFromGRPC(err),
		"Cloud registered asset %s and reserved the device name, but device PKI enrollment failed: %s. Before enrolling again, remove the reserved asset by running 'wendy cloud device unenroll --device %s' in a terminal.",
		assetID, grpcErrString(err), assetID)
}

func (s *mcpServer) handleCloudTunnel(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	localPort, err := ros2Int(req, "local_port", 0, 1, 65535)
	if err != nil {
		return errResult(errCodeInvalidArgument, err.Error()), nil
	}
	if localPort == 0 {
		return errResult(errCodeInvalidArgument, "local_port is required"), nil
	}
	remotePort, err := ros2Int(req, "remote_port", localPort, 1, 65535)
	if err != nil {
		return errResult(errCodeInvalidArgument, err.Error()), nil
	}
	protocol := stringParam(req, "protocol")
	if protocol == "" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		return errResult(errCodeInvalidArgument, `protocol must be "tcp" or "udp"`), nil
	}

	auth, err := s.cloudAuthEntry(stringParam(req, "cloud_grpc"))
	if err != nil {
		return cloudErrResult(err), nil
	}
	device, err := s.resolveCloudDevice(ctx, auth, stringParam(req, "device_name"))
	if err != nil {
		return cloudErrResult(err), nil
	}
	target := cloudCommandTarget(auth, device, stringParam(req, "broker_url"))
	s.mu.RLock()
	for _, existing := range s.cloudTunnels {
		if existing.info.Device == target.Selector && existing.brokerURL == stringParam(req, "broker_url") && existing.info.Protocol == protocol && existing.info.LocalPort == localPort && existing.info.RemotePort == remotePort {
			info := existing.info
			s.mu.RUnlock()
			return okResult(info), nil
		}
	}
	s.mu.RUnlock()
	// The v1 datagram and v1 broker tunnel need a broker connection; the v2
	// relay selects its own broker, so brokerConn stays nil there.
	var brokerConn *grpc.ClientConn
	if !device.isV2 {
		brokerConn, err = clouddefaults.DialBroker(auth, stringParam(req, "broker_url"))
		if err != nil {
			return cloudErrResult(err), nil
		}
	} else if stringParam(req, "broker_url") != "" {
		return errResult(errCodeInvalidArgument, "Cloud selects the authorized relay; broker_url is supported only for legacy sessions"), nil
	}
	closeBroker := func() {
		if brokerConn != nil {
			_ = brokerConn.Close()
		}
	}

	key := uuid.NewString()
	info := cloudTunnelInfo{ID: key, Protocol: protocol, Device: target.Selector, DeviceName: device.GetName(), DeviceID: device.key, CloudGRPC: target.CloudGRPC, LocalPort: localPort, RemotePort: remotePort, CreatedAt: time.Now().UTC()}
	tunnelCtx, cancel := context.WithCancel(context.Background())

	if protocol == "udp" {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort})
		if err != nil {
			cancel()
			closeBroker()
			return errResultf(errCodeInternal, "listening on udp 127.0.0.1:%d: %s", localPort, err.Error()), nil
		}
		if err := pc.SetWriteBuffer(65507); err != nil {
			cancel()
			_ = pc.Close()
			closeBroker()
			return errResultf(errCodeInternal, "configuring UDP forwarding buffer: %s", err.Error()), nil
		}
		session, err := device.openDatagram(tunnelCtx, brokerConn, auth, uint32(remotePort))
		if err != nil {
			cancel()
			_ = pc.Close()
			closeBroker()
			return errResult(errCodeDeviceUnreachable, mcpDatagramOpenError(err, device.GetName()).Error()), nil
		}

		info.LocalAddr = pc.LocalAddr().String()
		tunnel := &mcpCloudTunnel{info: info, cancel: cancel, udpConn: pc, session: session, brokerConn: brokerConn, brokerURL: stringParam(req, "broker_url")}
		if !s.addCloudTunnel(key, tunnel) {
			return errResult(errCodeInternal, "MCP server is shutting down"), nil
		}

		go func() {
			defer s.removeCloudTunnel(key, tunnel)
			_ = mcpServeUDPForward(tunnelCtx, pc, session, uint32(remotePort), mcpUDPFlowIdleTimeout)
		}()

		return okResult(info), nil
	}

	listenAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort))
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		cancel()
		closeBroker()
		return errResultf(errCodeInternal, "listening on %s: %s", listenAddr, err.Error()), nil
	}
	info.LocalAddr = ln.Addr().String()
	// Whether the device's agent advertises the raw preamble is learned from its
	// authenticated GetAgentVersion, as wendy cloud forward does. The channel is
	// lazy; any failure to probe keeps the plain OpenTCP behaviour.
	features := new(cloudrelay.TCPFeatures)
	var managementAgent *grpcclient.AgentConnection
	if device.isV2 {
		if agent, _, _, err := connectPinnedMCPCloudAgent(tunnelCtx, auth, device, "", grpc.WithChainUnaryInterceptor(features.ObserveVersion)); err == nil {
			managementAgent = agent
		}
	}

	tunnel := &mcpCloudTunnel{info: info, cancel: cancel, listener: ln, brokerConn: brokerConn, agent: managementAgent, brokerURL: stringParam(req, "broker_url")}
	if !s.addCloudTunnel(key, tunnel) {
		return errResult(errCodeInternal, "MCP server is shutting down"), nil
	}

	go func() {
		defer s.removeCloudTunnel(key, tunnel)
		for {
			tcpConn, err := ln.Accept()
			if err != nil {
				return
			}
			go mcpServeTunnelConn(tunnelCtx, tcpConn, func(c context.Context) (net.Conn, error) {
				var flow cloudrelay.TCPFlow
				if tunnel.agent != nil {
					flow = features.Flow(c, tunnel.agent.AgentService)
				}
				return device.openTunnelFlow(c, brokerConn, auth, uint32(remotePort), flow)
			})
		}
	}()

	return okResult(info), nil
}

func (s *mcpServer) handleCloudPing(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	deviceName := stringParam(req, "device_name")
	if deviceName == "" {
		return errResult(errCodeInvalidArgument, "device_name is required"), nil
	}
	count := intParam(req, "count", 4)
	if count < 1 || count > 20 {
		return errResult(errCodeInvalidArgument, "count must be between 1 and 20"), nil
	}

	auth, err := s.cloudAuthEntry(stringParam(req, "cloud_grpc"))
	if err != nil {
		return cloudErrResult(err), nil
	}

	// v2 sessions have no broker DATAGRAM/ping form (the v2 relay is TCP-only),
	// so ping RTT is measured with an agent-RPC round-trip over the authorized
	// tunnel, mirroring the CLI. Legacy sessions keep the v1 datagram echo.
	if isV2Session(auth) {
		conn, device, _, err := s.connectToCloudAgent(ctx, stringParam(req, "cloud_grpc"), deviceName, stringParam(req, "broker_url"))
		if err != nil {
			return cloudErrResult(err), nil
		}
		defer conn.Close()
		stats := mcpRunPingLoop(ctx, newMCPAgentRPCPingSession(ctx, conn), device.GetName(), count, time.Second, io.Discard)
		return mcpPingResult(stats, device.GetName()), nil
	}

	asset, err := s.pickCloudAsset(ctx, auth, deviceName)
	if err != nil {
		return cloudErrResult(err), nil
	}
	brokerConn, err := clouddefaults.DialBroker(auth, stringParam(req, "broker_url"))
	if err != nil {
		return errResult(errCodeDeviceUnreachable, err.Error()), nil
	}
	defer brokerConn.Close()

	session, err := mcpOpenDatagramSession(ctx, brokerConn, auth, asset.GetId())
	if err != nil {
		return errResult(errCodeDeviceUnreachable, mcpDatagramOpenError(err, asset.GetName()).Error()), nil
	}
	defer session.close()

	stats := mcpRunPingLoop(ctx, session, asset.GetName(), count, time.Second, io.Discard)
	return mcpPingResult(stats, asset.GetName()), nil
}

// mcpPingResult renders ping stats into a tool result, shared by the v1
// datagram and v2 agent-RPC arms. On zero replies it surfaces the transport
// error (mcpDatagramOpenError folds DeadlineExceeded/Unavailable into the
// offline/old-agent hint) or, for a silent device, the generic hint.
func mcpPingResult(stats mcpPingStats, name string) *mcpgo.CallToolResult {
	if stats.Received == 0 {
		if stats.Err != nil {
			return errResult(codeFromGRPC(stats.Err), mcpDatagramOpenError(stats.Err, name).Error())
		}
		return errResultf(errCodeDeviceUnreachable, "no replies from %s: the device may be offline or need a WendyOS update for ping support", name)
	}
	out := map[string]any{
		"sent":       stats.Sent,
		"received":   stats.Received,
		"min_rtt_ms": stats.Min.Seconds() * 1000,
		"avg_rtt_ms": stats.Avg.Seconds() * 1000,
		"max_rtt_ms": stats.Max.Seconds() * 1000,
	}
	return okResult(out)
}

// cloudResolveErr is returned by the cloud auth/asset-resolution helpers
// carrying the precise error_code the MCP layer should surface.
type cloudResolveErr struct {
	code errorCode
	msg  string
}

func (e *cloudResolveErr) Error() string { return e.msg }

// signInAgainHint ends the message for a session Wendy Cloud no longer accepts.
const signInAgainHint = "sign in again: call auth_login and show the user the link (or run 'wendy auth login' in a terminal)"

// enrollMintErrResult tells the assistant plainly when the name is the problem.
func enrollMintErrResult(name string, err error) *mcpgo.CallToolResult {
	if errors.Is(err, cloudenroll.ErrDeviceNameTaken) {
		return errResult(errCodeInvalidArgument, fmt.Sprintf("device name %s is already used by another device in this organization; call again with a different name", name))
	}
	return cloudErrResult(err)
}

// cloudErrResult maps an error from the cloud auth/asset-resolution helpers
// (cloudAuthEntry, pickCloudAsset, connectToCloudAgent, mcpListCloudAssets) to
// an MCP error result with the correct error_code.
func cloudErrResult(err error) *mcpgo.CallToolResult {
	return errResult(cloudErrDetail(err))
}

// cloudErrDetail is cloudErrResult's code and message. Tagged errors get their
// specific code; anything else (including real gRPC errors, which may be
// wrapped with fmt.Errorf %w) falls back to codeFromGRPC.
func cloudErrDetail(err error) (errorCode, string) {
	var re *cloudResolveErr
	if errors.As(err, &re) {
		return re.code, re.msg
	}
	code, msg := codeFromGRPC(err), grpcErrString(err)
	if code == errCodeAuthRequired {
		msg = fmt.Sprintf("Wendy Cloud did not accept the session (%s); %s", msg, signInAgainHint)
	}
	// The id travels on the error only: this server outlives any one call.
	if id := cloudrequest.ErrorCorrelationID(err); id != "" {
		msg += " (correlation id: " + id + ")"
	}
	return code, msg
}

func (s *mcpServer) cloudAuthEntry(cloudGRPC string) (*config.AuthConfig, error) {
	// MCP is non-interactive: pass a nil picker so resolution stops at the
	// persisted default (or errors when several sessions remain ambiguous).
	var auth *config.AuthConfig
	var err error
	if p := s.bindingPolicy(); p != nil {
		// A relay-fed run uses the session it started with; the binding
		// middleware has refused any cloud_grpc naming another.
		auth, err = p.session(s.currentConfig())
	} else {
		auth, err = config.ResolveAuth(s.currentConfig(), cloudGRPC, nil)
	}
	if errors.Is(err, config.ErrNotLoggedIn) {
		return nil, &cloudResolveErr{code: errCodeAuthRequired, msg: "not signed in to Wendy Cloud; call auth_login and show the user the link (or run 'wendy auth login' in a terminal)"}
	}
	if errors.Is(err, config.ErrMultipleSessions) {
		return nil, &cloudResolveErr{code: errCodeMultipleSessions, msg: "multiple auth sessions exist; pass cloud_grpc to select one, or set a default with 'wendy auth use'"}
	}
	if err == nil {
		// Per call too: the startup check saw one session, and a refreshed
		// token may carry a changed realm setting.
		if err := RealmAllowsMCP(auth); err != nil {
			return nil, &cloudResolveErr{code: errCodeDenied, msg: err.Error()}
		}
	}
	return auth, err
}

func cloudCommandTarget(auth *config.AuthConfig, asset interface{ GetName() string }, brokerURL string) commandTarget {
	if auth == nil || auth.CloudGRPC == "" || asset.GetName() == "" {
		return commandTarget{}
	}
	target := commandTarget{
		Device:    asset.GetName(),
		Transport: "cloud",
		CloudGRPC: auth.CloudGRPC,
		BrokerURL: brokerURL,
	}
	// A subprocess reloads credentials from disk. Pin the org/tenant and asset
	// as well as the endpoint so a concurrent context switch cannot redirect it
	// to a same-named robot in another organization.
	if device, ok := asset.(mcpCloudDevice); ok && len(auth.Certificates) > 0 {
		cert := auth.Certificates[0]
		var path string
		if device.isV2 && cert.TenantUUID() != "" && device.key != "" {
			path = fmt.Sprintf("/tenant/%s/asset/%s", cert.TenantUUID(), device.key)
		} else if !device.isV2 && cert.OrganizationID > 0 && device.legacyID > 0 {
			path = fmt.Sprintf("/org/%d/asset/%d", cert.OrganizationID, device.legacyID)
		}
		if path != "" {
			target.Selector = (&url.URL{Scheme: "cloud", Host: auth.CloudGRPC, Path: path}).String()
		}
	}
	return target
}

func (s *mcpServer) connectToCloudAgent(ctx context.Context, cloudGRPC, deviceName, brokerURL string) (*grpcclient.AgentConnection, mcpCloudDevice, commandTarget, error) {
	auth, err := s.cloudAuthEntry(cloudGRPC)
	if err != nil {
		return nil, mcpCloudDevice{}, commandTarget{}, err
	}
	device, err := s.resolveCloudDevice(ctx, auth, deviceName)
	if err != nil {
		return nil, mcpCloudDevice{}, commandTarget{}, err
	}
	return connectPinnedMCPCloudAgent(ctx, auth, device, brokerURL)
}

func connectPinnedMCPCloudAgent(ctx context.Context, auth *config.AuthConfig, device mcpCloudDevice, brokerURL string, extra ...grpc.DialOption) (*grpcclient.AgentConnection, mcpCloudDevice, commandTarget, error) {
	var err error

	// Legacy sessions dial the v1 broker; the v2 relay picks its own broker, so
	// there is no broker connection to hold for a v2 session.
	var brokerConn *grpc.ClientConn
	if !device.isV2 {
		brokerConn, err = clouddefaults.DialBroker(auth, brokerURL)
		if err != nil {
			return nil, mcpCloudDevice{}, commandTarget{}, err
		}
	} else if brokerURL != "" {
		return nil, mcpCloudDevice{}, commandTarget{}, fmt.Errorf("Cloud selects the authorized relay; broker_url is supported only for legacy sessions")
	}
	cleanupBroker := true
	defer func() {
		if cleanupBroker && brokerConn != nil {
			_ = brokerConn.Close()
		}
	}()

	// Provisioned agents serve mTLS on agentPort+1 (50052) for remote clients.
	certInfo := auth.Certificates[0]
	// The device mTLS inside the tunnel presents this captured leaf; once it
	// expires the device refuses it, so stop before asking Cloud (WDY-4396).
	var notAfter time.Time
	if leaf, err := certs.ParseStoredLeaf(certInfo.PemCertificate); err == nil {
		notAfter = leaf.NotAfter
	}
	dialOpt := clouddefaults.TunnelDialer(func(tunnelCtx context.Context) (net.Conn, error) {
		if !notAfter.IsZero() && time.Now().After(notAfter) {
			return nil, errors.New("this connection's sign-in expired; reconnect")
		}
		return device.openTunnel(tunnelCtx, brokerConn, auth, 50052)
	})

	var verifiedIdentity grpcclient.VerifiedServerIdentity
	tlsCfg, err := mcpCloudAgentTLSConfig(certInfo, device, &verifiedIdentity)
	if err != nil {
		return nil, mcpCloudDevice{}, commandTarget{}, err
	}
	grpcConn, err := grpc.NewClient(
		"passthrough:///cloud-tunnel",
		append([]grpc.DialOption{dialOpt, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))}, extra...)...,
	)
	if err != nil {
		return nil, mcpCloudDevice{}, commandTarget{}, fmt.Errorf("creating tunnelled gRPC connection: %w", err)
	}
	agentConn := grpcclient.NewFromConnWithVerifiedIdentity(grpcConn, &verifiedIdentity)
	agentConn.Host = device.GetName()
	if !device.isV2 {
		agentConn.MeshHost = meshname.Device(device.legacyID)
	}
	agentConn.IsMTLS = true
	agentConn.CertInfo = &certInfo
	agentConn.RegistryDialer = func(ctx context.Context, port int) (net.Conn, error) {
		return device.openTunnel(ctx, brokerConn, auth, uint32(port))
	}
	agentConn.Reconnect = func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		// Rebuild mTLS with the login on disk, not the captured one.
		current, err := mcpCurrentAuth(auth)
		if err != nil {
			return nil, err
		}
		next, _, _, err := connectPinnedMCPCloudAgent(ctx, current, device, brokerURL)
		return next, err
	}
	if brokerConn != nil {
		agentConn.AddCloser(brokerConn)
	}
	cleanupBroker = false
	return agentConn, device, cloudCommandTarget(auth, device, brokerURL), nil
}

func (s *mcpServer) pickCloudAsset(ctx context.Context, auth *config.AuthConfig, deviceName string) (*cloudpb.Asset, error) {
	assets, err := mcpListCloudAssets(ctx, auth, "", true)
	if err != nil {
		return nil, err
	}
	if deviceName == "" {
		if len(assets) == 0 {
			return nil, &cloudResolveErr{code: errCodeNotFound, msg: "no enrolled devices found for this org; enroll a device with cloud_enroll_device"}
		}
		if len(assets) == 1 {
			return assets[0], nil
		}
		return nil, &cloudResolveErr{code: errCodeInvalidArgument, msg: "multiple cloud devices found; pass device_name"}
	}

	lower := strings.ToLower(deviceName)
	var matched *cloudpb.Asset
	for _, a := range assets {
		if strings.ToLower(a.GetName()) == lower {
			if matched != nil {
				return nil, &cloudResolveErr{code: errCodeInvalidArgument, msg: fmt.Sprintf("multiple devices match %q; use a more specific name", deviceName)}
			}
			matched = a
		}
	}
	if matched == nil {
		// Numeric asset-id fallback: allows targeting unnamed (or
		// differently-named) devices by id, mirroring resolveCloudAsset's
		// fallback in commands/cloud_tunnel.go. No ambiguity check here —
		// ids are unique, unlike names, so unlike the name loop above a
		// second match can't happen.
		if id, err := strconv.Atoi(strings.TrimSpace(deviceName)); err == nil {
			for _, a := range assets {
				if a.GetId() == int32(id) {
					matched = a
					break
				}
			}
		}
	}
	if matched != nil {
		return matched, nil
	}

	// No match in the online-only listing (by name or id), including the
	// degenerate case where that listing was empty. Re-check the
	// offline-inclusive listing before concluding the device doesn't exist:
	// it may just be enrolled-but-unreachable right now.
	if err := s.offlineDeviceErr(ctx, auth, deviceName); err != nil {
		return nil, err
	}
	return nil, &cloudResolveErr{code: errCodeNotFound, msg: fmt.Sprintf("no device named %q found; call cloud_discover to list devices", deviceName)}
}

// offlineDeviceErr distinguishes "enrolled but currently offline" from
// "never enrolled" once the online-only asset listing has failed to produce
// a match for deviceName. It re-queries the cloud without the online-only
// filter; if the device turns up there (by name or numeric id — see
// clouddefaults.FindAssetByNameOrID), it's enrolled but unreachable right
// now, so that's reported as errCodeDeviceUnreachable instead of the
// generic NOT_FOUND the caller would otherwise return. Returns nil (not an
// error) both when the re-query also misses AND when the re-query itself
// fails (e.g. a transient cloud-API outage) — in both cases the caller's
// original NOT_FOUND message is preserved unchanged, mirroring
// upgradeOfflineResolveErr in commands/cloud_tunnel.go. Surfacing a re-query
// transport failure here instead would route through
// cloudErrResult/codeFromGRPC and, for an Unavailable-shaped status,
// mislabel a cloud-API outage as DEVICE_UNREACHABLE — implying this
// specific device is known-and-offline, when the lookup itself simply
// couldn't be completed.
func (s *mcpServer) offlineDeviceErr(ctx context.Context, auth *config.AuthConfig, deviceName string) error {
	all, err := mcpListCloudAssets(ctx, auth, "", false)
	if err != nil {
		return nil
	}
	if clouddefaults.FindAssetByNameOrID(all, deviceName) == nil {
		return nil
	}
	return &cloudResolveErr{code: errCodeDeviceUnreachable, msg: fmt.Sprintf("device %q is enrolled but currently reported offline; check the device's power and network connection, or call cloud_discover with online_only=false to list enrolled devices", deviceName)}
}

func mcpListCloudAssets(ctx context.Context, auth *config.AuthConfig, filter string, onlineOnly bool) ([]*cloudpb.Asset, error) {
	conn, err := mcpDialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	pageSize := int32(200)
	req := &cloudpb.ListAssetsRequest{
		OrganizationId:  int32(auth.Certificates[0].OrganizationID),
		IsComputeDevice: boolPtr(true),
		Limit:           &pageSize,
	}
	if filter != "" {
		req.Filter = &filter
	}
	if onlineOnly {
		req.OnlineOnly = boolPtr(true)
	}
	client := cloudpb.NewAssetServiceClient(conn)
	cloudCtx, err := mcpCloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	const maxAssets = 10_000
	var assets []*cloudpb.Asset
	for offset := int32(0); ; {
		req.Offset = &offset
		stream, err := client.ListAssets(cloudCtx, req)
		if err != nil {
			return nil, fmt.Errorf("listing devices: %w", err)
		}
		var page, total int32
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("listing devices: %w", err)
			}
			if len(assets) >= maxAssets {
				return nil, &cloudResolveErr{code: errCodeInvalidArgument, msg: fmt.Sprintf("cloud returned more than %d devices", maxAssets)}
			}
			assets = append(assets, resp.GetAsset())
			page++
			total = resp.GetTotal()
		}
		offset += page
		// Match the CLI's pagination, including its empty-page guard for a
		// changing roster or an inconsistent server-reported total.
		if page == 0 || offset >= total {
			break
		}
	}
	return assets, nil
}

func mcpCloudContext(ctx context.Context, auth *config.AuthConfig) (context.Context, error) {
	if len(auth.Certificates) == 0 {
		return ctx, nil
	}
	certInfo := auth.Certificates[0]
	md := metadata.MD{}
	// A DPoP-bound token goes out as DPoP via the shared interceptor
	// (mcpDialCloudGRPC installs it); only unbound API-key/legacy sessions carry
	// Bearer here (WDY-3107).
	if auth.HasAPIKey() && !cloudrequest.IsDPoPBound(auth) {
		bearerToken, err := auth.BearerToken()
		if err != nil {
			return nil, fmt.Errorf("loading API token: %w", err)
		}
		md.Set("authorization", "Bearer "+bearerToken)
	}
	// Legacy (urn:wendy) sessions only; see certXFCC in the CLI.
	if certInfo.PrincipalURI == "" {
		certHeader := fmt.Sprintf("URI=urn:wendy:org:%d:user:unknown", certInfo.OrganizationID)
		if certInfo.UserID != "" {
			certHeader = fmt.Sprintf("URI=urn:wendy:org:%d:user:%s", certInfo.OrganizationID, certInfo.UserID)
		}
		md.Set("x-wendy-client-cert", certHeader)
		md.Set("x-forwarded-client-cert", certHeader)
	}
	return metadata.NewOutgoingContext(ctx, md), nil
}

func mcpDialCloudGRPC(auth *config.AuthConfig) (*grpc.ClientConn, error) {
	if len(auth.Certificates) == 0 {
		return nil, fmt.Errorf("auth entry has no certificates; re-run 'wendy auth login'")
	}
	creds, err := clouddefaults.CloudTransportCredentials(auth.CloudGRPC, &auth.Certificates[0])
	if err != nil {
		return nil, err
	}
	dialOptions := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
	// Per-RPC DPoP proof for a cnf-bound token; nil for unbound sessions.
	dialOptions = append(dialOptions, cloudrequest.DPoPDialOptions(auth, cloudTokenProvider(auth))...)
	dialOptions = append(dialOptions, cloudrequest.CorrelationIDDialOptions()...)
	conn, err := grpc.NewClient(auth.CloudGRPC, dialOptions...)
	if err != nil {
		return nil, fmt.Errorf("connecting to cloud: %w", err)
	}
	return conn, nil
}

// dpopTokenProviderFn supplies each cloud RPC's access token. Nil — the
// default, and what tests that build a server from an in-memory Config get —
// means mcpDPoPTokenProvider. A package variable like reloadConfigFn: one
// server runs per process.
var dpopTokenProviderFn func(*config.AuthConfig) cloudrequest.DPoPTokenProvider

// SetDPoPTokenProvider makes cloud tools take each RPC's access token from fn,
// which may refresh it. wendy-auth access tokens last an hour and the server
// runs for days, so the CLI installs its refreshing provider. Call it once,
// before Start.
func SetDPoPTokenProvider(fn func(*config.AuthConfig) cloudrequest.DPoPTokenProvider) {
	dpopTokenProviderFn = fn
}

// cloudTokenProvider is the DPoP token source for auth. When it cannot produce
// a token the session needs a new sign-in, so the error becomes AUTH_REQUIRED;
// a cancelled call or an unreachable wendy-auth keeps its own error.
func cloudTokenProvider(auth *config.AuthConfig) cloudrequest.DPoPTokenProvider {
	newProvider := mcpDPoPTokenProvider
	if dpopTokenProviderFn != nil {
		newProvider = dpopTokenProviderFn
	}
	provider := newProvider(auth)
	return func(ctx context.Context) (string, crypto.Signer, error) {
		token, key, err := provider(ctx)
		var netErr net.Error
		if err != nil && ctx.Err() == nil && !errors.As(err, &netErr) {
			return "", nil, &cloudResolveErr{
				code: errCodeAuthRequired,
				msg:  fmt.Sprintf("the Wendy Cloud session could not be renewed (%v); %s", err, signInAgainHint),
			}
		}
		return token, key, err
	}
}

// mcpDPoPTokenProvider returns the stored access token and its bound ML-DSA key
// for a DPoP proof, without refreshing it. It serves until the CLI installs its
// refreshing provider (SetDPoPTokenProvider); an expired token fails at Cloud.
func mcpDPoPTokenProvider(auth *config.AuthConfig) cloudrequest.DPoPTokenProvider {
	return func(context.Context) (string, crypto.Signer, error) {
		keyPEM, err := auth.OAuthDPoPKey()
		if err != nil {
			return "", nil, fmt.Errorf("DPoP: loading bound key: %w", err)
		}
		key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
		if err != nil {
			return "", nil, fmt.Errorf("DPoP: parsing bound key: %w", err)
		}
		return auth.APIKey, key, nil
	}
}

func mcpOpenBrokerTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32, remotePort uint32) (net.Conn, error) {
	cloudCtx, err := mcpCloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	stream, err := cloudpb.NewTunnelBrokerServiceClient(brokerConn).ClientTunnel(cloudCtx)
	if err != nil {
		return nil, fmt.Errorf("opening tunnel stream: %w", err)
	}
	if err := stream.Send(&cloudpb.ClientTunnelMessage{
		Content: &cloudpb.ClientTunnelMessage_Open{
			Open: &cloudpb.ClientTunnelOpen{
				AssetId: assetID,
				Host:    "localhost",
				Port:    remotePort,
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("sending tunnel open: %w", err)
	}

	local, remote := net.Pipe()
	// Record the broker's verdict (a non-EOF stream end) on the local end so
	// callers see why the tunnel died instead of a bare EOF; see BrokerTunnelConn.
	tunnel := clouddefaults.NewBrokerTunnelConn(local)
	go func() {
		defer remote.Close()
		for {
			msg, err := stream.Recv()
			if err != nil {
				tunnel.Fail(err)
				break
			}
			if len(msg.Payload) > 0 {
				if _, err := remote.Write(msg.Payload); err != nil {
					break
				}
			}
			if msg.HalfClose {
				break
			}
		}
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, readErr := remote.Read(buf)
			if n > 0 {
				payload := make([]byte, n)
				copy(payload, buf[:n])
				if err := stream.Send(&cloudpb.ClientTunnelMessage{
					Content: &cloudpb.ClientTunnelMessage_Data{
						Data: &cloudpb.TunnelData{Payload: payload},
					},
				}); err != nil {
					break
				}
			}
			if readErr != nil {
				if readErr == io.EOF {
					_ = stream.Send(&cloudpb.ClientTunnelMessage{
						Content: &cloudpb.ClientTunnelMessage_Data{
							Data: &cloudpb.TunnelData{HalfClose: true},
						},
					})
				}
				break
			}
		}
		_ = stream.CloseSend()
	}()
	return tunnel, nil
}

func mcpServeTunnelConn(ctx context.Context, tcpConn net.Conn, dial func(context.Context) (net.Conn, error)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClose := context.AfterFunc(ctx, func() { _ = tcpConn.Close() })
	defer stopClose()
	defer tcpConn.Close()
	tunnelConn, err := dial(ctx)
	if err != nil {
		return
	}
	defer tunnelConn.Close()
	done := make(chan struct{}, 2)
	relay := func(dst io.Writer, src io.Reader) {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(dst, src)
	}
	go relay(tunnelConn, tcpConn)
	go relay(tcpConn, tunnelConn)
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func cloudAssetToMap(a *cloudpb.Asset) map[string]any {
	out := map[string]any{
		"id":                 a.GetId(),
		"organization_id":    a.GetOrganizationId(),
		"name":               a.GetName(),
		"asset_type":         a.GetAssetType(),
		"is_compute_device":  a.GetIsComputeDevice(),
		"created_at_unix_ns": int64(0),
	}
	if a.GetCreatedAt() != nil {
		out["created_at_unix_ns"] = a.GetCreatedAt().AsTime().UnixNano()
	}
	if a.DeviceType != nil {
		out["device_type"] = a.GetDeviceType()
	}
	if a.Architecture != nil {
		out["architecture"] = a.GetArchitecture()
	}
	if a.OsType != nil {
		out["os_type"] = a.GetOsType()
	}
	if a.OsVersion != nil {
		out["os_version"] = a.GetOsVersion()
	}
	if a.IpAddress != nil {
		out["ip_address"] = a.GetIpAddress()
	}
	return out
}

func validatePort(port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("must be between 1 and 65535")
	}
	return nil
}

func boolPtr(v bool) *bool {
	return &v
}

// mcpCloudAgentTLSConfig is shared by initial connection and reconnect, keeping
// the selected inventory identity mandatory in both handshakes.
func mcpCloudAgentTLSConfig(certInfo config.CertificateInfo, device mcpCloudDevice, verified *grpcclient.VerifiedServerIdentity) (*tls.Config, error) {
	keyPEM, err := certInfo.PrivateKeyPEM()
	if err != nil {
		return nil, fmt.Errorf("loading client key: %w", err)
	}
	client, err := certs.TLSKeyPair(certInfo.PemCertificate, certInfo.PemCertificateChain, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("loading agent mTLS cert: %w", err)
	}
	expected := device.expectedIdentity(certInfo)
	verify, err := certs.BuildServerVerifyConnection(certs.ServerVerifyOpts{
		ChainPEM:                 certInfo.PemCertificateChain,
		ExpectedOrgID:            int32(certInfo.OrganizationID),
		ExpectedIdentity:         &expected,
		OnVerifiedServerIdentity: verified.Observe,
	})
	if err != nil {
		return nil, fmt.Errorf("building TLS verifier: %w", err)
	}
	return &tls.Config{
		Certificates:       []tls.Certificate{client},
		InsecureSkipVerify: true, // VerifyConnection enforces chain and selected device identity.
		VerifyConnection:   verify,
		MinVersion:         tls.VersionTLS12,
	}, nil
}
