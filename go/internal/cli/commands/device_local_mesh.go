package commands

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

var resolveLocalMeshTopologyTarget = resolveTargetInner
var resolveLocalMeshTarget = resolveTarget
var errNoLocalMeshSettings = errors.New("specify a Wendy Net setting; omitted flags preserve saved settings; run without flags in an interactive terminal to choose settings")
var readLocalOperatorTopology = sessionbroker.ReadOperatorTopology
var observedLocalMeshTopologyIdentity = func(conn *grpcclient.AgentConnection) (certs.WendyIdentity, bool) {
	return conn.ObservedServerIdentity()
}

const localMeshTopologyTimeout = 15 * time.Second

const (
	nanLowBandFlag  = "nan-2ghz"
	nanHighBandFlag = "nan-5ghz"
)

func newNetCmd() *cobra.Command {
	cmd := newDeviceLocalMeshCmd()
	cmd.Use = "net"
	cmd.Aliases = nil
	return cmd
}
func newLegacyDeviceLocalMeshCmd() *cobra.Command {
	cmd := newDeviceLocalMeshCmd()
	cmd.Hidden = true
	return cmd
}

// Register this constructor under the device command's manage group.
func newDeviceLocalMeshCmd() *cobra.Command {
	root := &cobra.Command{Use: "wendy-net", Aliases: []string{"local-mesh", "nan-mesh"}, Short: "Manage Wendy Net connections and Internet sharing",
		Long: "Use connect and disconnect to join or leave Wendy Net from this computer. Use configure and status with --device to manage a device discovered by wendy discover. Omitted device settings are preserved; reading status does not enable mesh participation."}
	configure := &cobra.Command{
		Use:   "configure",
		Short: "Update selected Wendy Net settings",
		Long: "Set link limits per carrier. Outgoing counts connections this device starts. " +
			"The maximum counts incoming and outgoing connections together.\n\n" +
			"Omitted options keep their saved values. Run wendy net status to see the current settings.",
		Example: "  wendy net configure --device my-device --wifi-outgoing-links=2 --wifi-max-links=3",
		Args:    cobra.NoArgs,
	}
	configure.Flags().Bool("participate", false, "Join and relay Wendy Net (false leaves the mesh; saved connection settings are retained)")
	configure.Flags().Bool("roam", false, "Use Wendy Net Internet when an independent uplink is unavailable")
	configure.Flags().Bool("share-uplink", false, "Share this device's own Internet connection with Wendy Net")
	configure.Flags().Bool("nan", false, "Connect over Wi-Fi Aware (NAN)")
	for _, band := range []struct{ flag, label string }{{nanLowBandFlag, "2.4 GHz"}, {nanHighBandFlag, "5 GHz"}} {
		configure.Flags().Bool(band.flag, true, "Enable WendyOS Wi-Fi Aware data on "+band.label)
		configure.Flags().Uint32(band.flag+"-channel", 0, "Set the WendyOS Wi-Fi Aware "+band.label+" data channel")
		configure.Flags().Uint32(band.flag+"-slots", 0, "Set the WendyOS Wi-Fi Aware "+band.label+" data slots (1–31)")
	}
	configure.Flags().Bool("ble", false, "Connect over Bluetooth Low Energy")
	configure.Flags().String("ble-mode", "", "BLE radio profile: off, normal, coded-s2 or coded-s8 (Lite profile changes restart the device)")
	configure.Flags().Bool("ethernet", false, "Discover local net peers over Ethernet")
	configure.Flags().Bool("infrastructure-wifi", false, "Discover local net peers over infrastructure Wi-Fi")
	configure.Flags().Bool("lite-usb", false, "WendyOS: discover attached Wendy Lite relays over USB (enabled on fresh installations)")
	configure.Flags().Bool("espnow", false, "Lite: connect over ESP-NOW. Supported multi-carrier boards enable it by default. The constrained C6 starts with Wi-Fi.")
	configure.Flags().Uint32("espnow-channel", 0, "Lite: ESP-NOW 2.4 GHz channel")
	configure.Flags().String("espnow-rate", "", "Lite: preferred ESP-NOW unicast rate in Mbit/s (default, 1, 2, 6, 12, 24)")
	for _, carrier := range meshLimitCarriers {
		configure.Flags().Uint32(carrier.flag+"-outgoing-links", 0, carrier.platform+"Limit how many "+carrier.label+" mesh connections this device starts")
		configure.Flags().Uint32(carrier.flag+"-max-links", 0, carrier.platform+"Limit the total number of "+carrier.label+" mesh connections in both directions")
	}
	for _, flag := range legacyLiteLimitFlags {
		configure.Flags().Uint32(flag.name, 0, flag.help)
		_ = configure.Flags().MarkDeprecated(flag.name, flag.help)
	}
	configure.RunE = func(cmd *cobra.Command, _ []string) error {
		limitsChanged := hasMeshLimitFlags(cmd)
		nanScheduleChanged := nanBandChanged(cmd, nanLowBandFlag) || nanBandChanged(cmd, nanHighBandFlag)
		changed := limitsChanged || nanScheduleChanged
		for _, name := range append([]string{"participate", "roam", "share-uplink", "nan", "ble", "ble-mode", "ethernet", "infrastructure-wifi", "lite-usb"}, liteNetOnlyFlags...) {
			changed = changed || cmd.Flags().Changed(name)
		}
		interactive := !changed && !jsonOutput && isInteractiveTerminal()
		if !changed && !interactive {
			return errNoLocalMeshSettings
		}
		if cmd.Flags().Changed("ble-mode") {
			if cmd.Flags().Changed("ble") {
				return fmt.Errorf("choose --ble-mode or --ble, not both")
			}
			mode, _ := cmd.Flags().GetString("ble-mode")
			switch mode {
			case "off", "normal", "coded-s2", "coded-s8":
			default:
				return fmt.Errorf("--ble-mode must be off, normal, coded-s2 or coded-s8")
			}
		}
		target, err := resolveLocalMeshTarget(cmd.Context(), SuppressUpdateCheck(), SuppressPickerEnroll())
		if err != nil {
			return err
		}
		defer target.Close()
		if target.External != nil {
			if nanScheduleChanged {
				return fmt.Errorf("Wi-Fi Aware data band settings require a WendyOS agent")
			}
			return configureLiteNet(cmd, target)
		}
		for _, name := range liteNetOnlyFlags {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--%s applies to Wendy Lite peers", name)
			}
		}
		if target.Agent == nil || target.Agent.Conn == nil {
			return fmt.Errorf("Wendy Net settings require a WendyOS agent")
		}
		client := pb.NewWendyLocalMeshAdminServiceClient(target.Agent.Conn)
		if nanScheduleChanged || limitsChanged || cmd.Flags().Changed("lite-usb") {
			current, err := client.GetLocalMeshStatus(cmd.Context(), &pb.GetLocalMeshStatusRequest{})
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("lite-usb") && (current.GetConfigured() == nil || current.GetConfigured().LiteUsb == nil) {
				return fmt.Errorf("this agent does not support the Lite USB setting")
			}
			if limitsChanged && current.GetConfigured().GetLimits() == nil {
				return fmt.Errorf("this agent does not support per-carrier link limits")
			}
			if nanScheduleChanged && (current.GetConfigured().GetNanLowBand() == nil || current.GetConfigured().GetNanHighBand() == nil) {
				return fmt.Errorf("this WendyOS agent does not support Wi-Fi Aware data band settings")
			}
		}
		if cmd.Flags().Changed("ble-mode") {
			if cmd.Flags().Changed("ble") {
				return fmt.Errorf("choose --ble-mode or --ble, not both")
			}
			mode, _ := cmd.Flags().GetString("ble-mode")
			if mode != "off" {
				if target.Agent == nil || target.Agent.Conn == nil {
					return fmt.Errorf("BLE settings require an agent connection")
				}
				if _, err := pb.NewWendyBluetoothServiceClient(target.Agent.Conn).ConfigureBluetoothRadio(cmd.Context(), &pb.ConfigureBluetoothRadioRequest{MeshMode: mode}); err != nil {
					return err
				}
			}
			if err := cmd.Flags().Set("ble", fmt.Sprint(mode != "off")); err != nil {
				return err
			}
		}
		req, err := localMeshRequest(cmd)
		if err != nil && !interactive {
			return err
		}
		if interactive {
			req, err = interactiveLocalMeshRequest(cmd.Context(), client)
			if err != nil {
				return err
			}
			if req == nil {
				cmd.Println("Wendy Net settings unchanged.")
				return nil
			}
		}
		response, err := client.ConfigureLocalMesh(cmd.Context(), req)
		if err != nil {
			return err
		}
		if nanScheduleChanged && (response.GetConfigured().GetNanLowBand() == nil || response.GetConfigured().GetNanHighBand() == nil) {
			return fmt.Errorf("the agent did not confirm the Wi-Fi Aware data band settings")
		}
		return printLocalMeshStatus(cmd, response)
	}
	inspect := &cobra.Command{Use: "status", Short: "Show saved Wendy Net settings and runtime state", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		target, err := resolveTarget(cmd.Context(), SuppressUpdateCheck())
		if err != nil {
			return err
		}
		defer target.Close()
		if target.External != nil {
			return inspectLiteNet(cmd, target)
		}
		if target.Agent == nil || target.Agent.Conn == nil {
			return fmt.Errorf("Wendy Net status requires a WendyOS agent")
		}
		client := pb.NewWendyLocalMeshAdminServiceClient(target.Agent.Conn)
		response, err := client.GetLocalMeshStatus(cmd.Context(), &pb.GetLocalMeshStatusRequest{})
		if err != nil {
			return err
		}
		return printLocalMeshStatus(cmd, response)
	}}
	root.AddCommand(configure, inspect, newDeviceLocalMeshTopologyCmd(), newDeviceOperatorMeshConnectCmd(), newDeviceOperatorMeshDisconnectCmd(), newDeviceMeshForwardCmd(), newDeviceMeshServicesCmd())
	return root
}

func newDeviceLocalMeshTopologyCmd() *cobra.Command {
	var observation, localCLI, full, watch bool
	cmd := &cobra.Command{
		Use:   "topology",
		Short: "Show local routes or the full mesh graph",
		Long:  "Show the selected WendyOS or Wendy Lite device's view of the mesh, or this computer's running Wendy Net router with --local-cli. Each router has its own view; a listed route does not guarantee the destination is currently reachable. Use --full through any participating device to see the entire component. Add --watch for live updates and --json for complete details.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if watch && !full {
				return fmt.Errorf("--watch requires --full")
			}
			if full {
				if localCLI || observation {
					return fmt.Errorf("--full cannot be combined with --local-cli or --observation")
				}
				return runFullMeshTopology(cmd, watch)
			}
			if observation && !jsonOutput {
				return fmt.Errorf("--observation requires --json")
			}
			var topology *pb.LocalMeshTopology
			var reporter topologyReporter
			var err error
			if localCLI {
				if cmd.Flags().Changed("device") || cmd.InheritedFlags().Changed("device") {
					return fmt.Errorf("choose --local-cli for this computer or --device for a device, not both")
				}
				topology, err = readCLIReporter(cmd.Context())
				reporter.platform = "wendy-cli"
				if !jsonOutput {
					reporter.hostname, _ = os.Hostname()
				}
			} else {
				topology, reporter, err = readLocalMeshReporter(cmd.Context())
			}
			if observation {
				return printLocalMeshObservation(cmd, topology, err, reporter.platform)
			}
			if err != nil {
				return err
			}
			return printLocalMeshTopology(cmd, topology, reporter)
		},
	}
	cmd.Flags().BoolVar(&full, "full", false, "Read the full mesh graph through the selected device")
	cmd.Flags().BoolVar(&watch, "watch", false, "Follow changes with --full (one graph per line with --json)")
	cmd.Flags().BoolVar(&localCLI, "local-cli", false, "Read this computer's running Wendy Net router without starting or enabling it")
	cmd.Flags().BoolVar(&observation, "observation", false, "With --json, include whether topology is supported, available and authorized")
	return cmd
}

// ReadOperatorTopology authenticates the selected private broker and validates
// the actual operator principal/installation binding. There is no target TLS.
func readCLIReporter(parent context.Context) (*pb.LocalMeshTopology, error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	snapshot, err := readLocalOperatorTopology(ctx)
	if errors.Is(err, sessionbroker.ErrUnavailable) {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, status.Error(codes.Unavailable, "the existing CLI router returned no topology")
	}
	if snapshot.Status == nil {
		snapshot.Status = &pb.LocalMeshStatus{RuntimeAvailable: snapshot.RuntimeAvailable, Configured: &pb.LocalMeshConfiguration{Participate: snapshot.RuntimeAvailable}, AuthenticatedPeers: uint32(len(snapshot.Peers)), State: "waiting-for-peers", Detail: "Wendy Net router on this computer, using the selected sign-in profile."}
		if snapshot.RuntimeAvailable && len(snapshot.Peers) > 0 {
			snapshot.Status.State = "mesh-active"
		}
	}
	return snapshot, nil
}

type topologyReporter struct {
	platform string
	hostname string
	fallback string
}

func topologySelection(parent context.Context) (bool, []resolveOption) {
	_, cloudCommand := cloudDeviceConfigFromContext(parent)
	pick := deviceFlag == "" && !cloudCommand && os.Getenv("WENDY_AGENT_SOCKET") == "" && !jsonOutput && isInteractiveTerminal()
	options := []resolveOption{ReadOnlyMonitoring()}
	if pick {
		// Use the shared picker's enrollment action when the user requests it.
		options = append(options, func(cfg *resolveConfig) { cfg.disablePickerEnroll = false })
	}
	return pick, options
}

func readLocalMeshReporter(parent context.Context) (*pb.LocalMeshTopology, topologyReporter, error) {
	pick, options := topologySelection(parent)
	ctx := parent
	var cancel context.CancelFunc
	if pick {
		// Start the connection timeout after selection so the user has time to choose.
		ctx = context.WithValue(parent, monitoringPickerTimeoutKey{}, localMeshTopologyTimeout)
	} else {
		ctx, cancel = context.WithTimeout(parent, localMeshTopologyTimeout)
		defer cancel()
	}
	target, err := resolveLocalMeshTopologyTarget(ctx, options...)
	if err != nil {
		return nil, topologyReporter{}, err
	}
	if target == nil {
		return nil, topologyReporter{}, fmt.Errorf("no device selected for mesh topology; discover a device and select it with --device")
	}
	defer target.Close()
	if target.External != nil {
		provider, ok := target.Provider.(interface {
			NetTopology(context.Context, models.ExternalDevice) (*pb.LocalMeshTopology, error)
		})
		if !ok {
			return nil, topologyReporter{}, status.Error(codes.Unimplemented, "mesh topology is not supported for the selected device or connection")
		}
		liteCtx, stopLite := context.WithTimeout(parent, litetopology.SetupBudget+litetopology.AggregateBudget)
		defer stopLite()
		snapshot, err := provider.NetTopology(liteCtx, *target.External)
		return snapshot, topologyReporter{
			platform: "wendy-lite",
			hostname: target.External.ConnectionInfo["hostname"],
			fallback: target.External.DisplayName,
		}, err
	}
	conn := target.Agent
	if conn == nil {
		return nil, topologyReporter{}, fmt.Errorf("mesh topology requires a WendyOS agent or a supported Wendy Lite device")
	}
	if conn.Conn == nil {
		return nil, topologyReporter{}, fmt.Errorf("mesh topology requires a WendyOS agent or a supported Wendy Lite device")
	}
	if pick {
		ctx, cancel = context.WithTimeout(parent, localMeshTopologyTimeout)
		defer cancel()
	}
	client := pb.NewWendyLocalMeshAdminServiceClient(conn.Conn)
	topology, err := client.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
	if err != nil {
		return nil, topologyReporter{}, fmt.Errorf("reading the device's mesh topology: %w", err)
	}
	peer, verified := observedLocalMeshTopologyIdentity(conn)
	if !verified {
		return nil, topologyReporter{}, status.Error(codes.Unauthenticated, "the identity of the device returning mesh topology could not be verified")
	}
	if err := browserauth.ValidateTopologyReporter(topology, peer); err != nil {
		return nil, topologyReporter{}, err
	}
	version, _ := conn.CachedAgentVersion()
	return topology, topologyReporter{
		platform: "wendyos",
		hostname: version.GetHostname(),
		fallback: cmp.Or(conn.SimulatorName, target.PinKey, conn.DevicePinKey, conn.Host),
	}, nil
}

func printLocalMeshObservation(cmd *cobra.Command, topology *pb.LocalMeshTopology, readErr error, platform string) error {
	var observation browserauth.TopologyObservation
	if readErr != nil {
		observation = browserauth.TopologyFailure(readErr)
	} else {
		data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(topology)
		if err != nil {
			observation = browserauth.TopologyFailure(err)
		} else {
			observation = browserauth.TopologyObservation{Status: "ok", Topology: data, ObservedAt: time.Now().UTC(), Platform: platform}
		}
	}
	if platform != "" {
		observation.Platform = platform
	}
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(observation)
}

func printLocalMeshTopology(cmd *cobra.Command, topology *pb.LocalMeshTopology, reporter topologyReporter) error {
	if topology == nil {
		return fmt.Errorf("agent returned no local topology snapshot")
	}
	if jsonOutput {
		data, err := (protojson.MarshalOptions{Indent: "  ", EmitUnpopulated: true}).Marshal(topology)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return err
	}
	captured := "unknown"
	if topology.GetCapturedAtUnixMs() > 0 {
		captured = time.UnixMilli(topology.GetCapturedAtUnixMs()).UTC().Format(time.RFC3339Nano)
	}
	name, peers := topologyNodes(topology, reporter)
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Reporter: %s\nNet address: %s\nCaptured: %s\nRuntime available: %t\nState: %s\n%s\nObserved peers: %d\nDirect links: %d\nRoutes: %d\nRoute announcements: %d\nSnapshot truncated: %t\nUse --json for peer, route and proof details.\n",
		topology.GetSelfPrincipal(), topology.GetSelfMeshAddress(), captured, topology.GetRuntimeAvailable(),
		localNetStateLabel(topology.GetStatus().GetState()), topology.GetStatus().GetDetail(), len(peers), len(topology.GetPeers()),
		len(topology.GetRoutes()), len(topology.GetAnnouncements()), topology.GetTruncated())
	if err != nil {
		return err
	}
	return printTopologyGraph(cmd.OutOrStdout(), name, peers)
}

func localMeshRequest(cmd *cobra.Command) (*pb.ConfigureLocalMeshRequest, error) {
	req := &pb.ConfigureLocalMeshRequest{}
	for _, field := range []struct {
		name string
		dest **bool
	}{{"participate", &req.Participate}, {"roam", &req.Roam}, {"share-uplink", &req.ShareUplink}, {"nan", &req.Nan}, {"ble", &req.Ble}, {"ethernet", &req.Ethernet}, {"infrastructure-wifi", &req.InfrastructureWifi}, {"lite-usb", &req.LiteUsb}} {
		if cmd.Flags().Changed(field.name) {
			value, err := cmd.Flags().GetBool(field.name)
			if err != nil {
				return nil, err
			}
			*field.dest = &value
		}
	}
	limits := &pb.LocalMeshCarrierLimits{}
	for _, field := range []struct {
		name string
		dest **pb.LocalMeshLinkLimits
	}{
		{"wifi", &limits.Wifi}, {"ethernet", &limits.Ethernet}, {"ble", &limits.Ble}, {"nan", &limits.Nan}, {"tcp", &limits.Tcp},
	} {
		if out, total := meshLimitFlags(cmd, field.name); out != nil || total != nil {
			*field.dest = &pb.LocalMeshLinkLimits{Outgoing: out, Max: total}
			req.Limits = limits
		}
	}
	req.NanLowBand = nanBandRequest(cmd, nanLowBandFlag)
	req.NanHighBand = nanBandRequest(cmd, nanHighBandFlag)
	if req.LiteUsb == nil && req.Limits == nil && req.Participate == nil && req.Roam == nil && req.ShareUplink == nil && req.Nan == nil && req.Ble == nil && req.Ethernet == nil && req.InfrastructureWifi == nil && req.NanLowBand == nil && req.NanHighBand == nil {
		return nil, errNoLocalMeshSettings
	}
	return req, nil
}

func nanBandChanged(cmd *cobra.Command, flag string) bool {
	flags := cmd.Flags()
	return flags.Changed(flag) || flags.Changed(flag+"-channel") || flags.Changed(flag+"-slots")
}

func nanBandRequest(cmd *cobra.Command, flag string) *pb.WiFiAwareDataBand {
	if !nanBandChanged(cmd, flag) {
		return nil
	}
	out := &pb.WiFiAwareDataBand{}
	flags := cmd.Flags()
	if flags.Changed(flag) {
		enabled, _ := flags.GetBool(flag)
		out.Enabled = &enabled
	}
	if flags.Changed(flag + "-channel") {
		channel, _ := flags.GetUint32(flag + "-channel")
		out.Channel = &channel
	}
	if flags.Changed(flag + "-slots") {
		slots, _ := flags.GetUint32(flag + "-slots")
		out.Slots = &slots
	}
	return out
}

func localNetStateLabel(state string) string {
	if state == "mesh-active" {
		return "Local peers active"
	}
	return state
}

func printLocalMeshStatus(cmd *cobra.Command, status *pb.LocalMeshStatus) error {
	if jsonOutput {
		data, err := (protojson.MarshalOptions{Indent: "  ", EmitUnpopulated: true}).Marshal(status)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return err
	}
	configured := status.GetConfigured()
	if configured != nil && configured.LiteUsb != nil {
		cmd.Printf("Lite USB: %t\n", configured.GetLiteUsb())
	}
	var bands string
	for _, band := range []struct {
		label string
		cfg   *pb.WiFiAwareDataBand
	}{{"2.4 GHz", configured.GetNanLowBand()}, {"5 GHz", configured.GetNanHighBand()}} {
		if band.cfg != nil {
			bands += fmt.Sprintf("NAN %s data: %t (channel %d, %d slots)\n", band.label, band.cfg.GetEnabled(), band.cfg.GetChannel(), band.cfg.GetSlots())
		}
	}
	cmd.Printf("Participate: %t\nRoam: %t\nShare uplink: %t\nNAN: %t\n%sBLE: %t\nEthernet: %t\nInfrastructure Wi-Fi: %t\nTCP listen: %s\nConfigured TCP peers: %d\nAuthenticated peers: %d\nGateway principal: %s\nState: %s\n%s\n",
		configured.GetParticipate(), configured.GetRoam(), configured.GetShareUplink(), configured.GetNan(), bands, configured.GetBle(), configured.GetEthernet(), configured.GetInfrastructureWifi(), configured.GetTcpListen(), configured.GetConfiguredTcpPeers(),
		status.GetAuthenticatedPeers(), status.GetGatewayPrincipal(), localNetStateLabel(status.GetState()), status.GetDetail())
	limits := configured.GetLimits()
	printMeshLimit(cmd, "Wi-Fi", limits.GetWifi())
	printMeshLimit(cmd, "Ethernet", limits.GetEthernet())
	printMeshLimit(cmd, "BLE", limits.GetBle())
	printMeshLimit(cmd, "NAN", limits.GetNan())
	printMeshLimit(cmd, "TCP", limits.GetTcp())
	printMeshLimit(cmd, "ESP-NOW", limits.GetEspnow())
	return nil
}

var meshLimitCarriers = []struct{ flag, label, platform string }{
	{"wifi", "Wi-Fi", ""}, {"ble", "BLE", ""},
	{"ethernet", "Ethernet", ""}, {"nan", "Wi-Fi Aware", ""},
	{"tcp", "configured TCP", "WendyOS: "}, {"espnow", "ESP-NOW", "Lite: "},
}

func meshLimitFlags(cmd *cobra.Command, carrier string) (outgoing, total *uint32) {
	read := func(flag string) *uint32 {
		if !cmd.Flags().Changed(flag) {
			return nil
		}
		value, _ := cmd.Flags().GetUint32(flag)
		return &value
	}
	return read(carrier + "-outgoing-links"), read(carrier + "-max-links")
}

func hasMeshLimitFlags(cmd *cobra.Command) bool {
	for _, carrier := range meshLimitCarriers {
		if out, total := meshLimitFlags(cmd, carrier.flag); out != nil || total != nil {
			return true
		}
	}
	return false
}

func printMeshLimit(cmd *cobra.Command, name string, limits interface {
	GetOutgoing() uint32
	GetMax() uint32
}) {
	if limits.GetMax() != 0 {
		cmd.Printf("%s mesh links: %d outgoing / %d max\n", name, limits.GetOutgoing(), limits.GetMax())
	}
}
