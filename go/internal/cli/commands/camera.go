package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
)

func newCameraCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "camera",
		Short: "Manage cameras on the target device",
	}
	cmd.AddCommand(
		newCameraListCmd(),
		newCameraViewCmd(),
		// "watch" is a hidden alias for "view": it just works for muscle memory
		// but stays out of help to keep the listed commands focused.
		newCameraWatchCmd(),
		// "frames" is the measurement surface beside the picture one: colour
		// plus depth aligned to it, with a declared-requirement refusal. See
		// camera_frames.go.
		newCameraFramesCmd(),
		newCameraMetadataCmd(),
		newCameraLoginCmd(),
		newCameraForgetCmd(),
		newCameraTestCmd(),
		newCameraControlsCmd(),
		newCameraSetControlCmd(),
		newCameraDHCPCmd(),
	)
	return cmd
}

type cameraAction uint8

const (
	cameraCapture cameraAction = iota
	cameraRawCapture
	cameraStableIDCapture
	cameraCustomCapture
	cameraNetworkManagement
	cameraV4L2Controls
)

// Swift serves camera listing, video and USB controls, enrolled or not, like
// the Linux agent, but never serves network-camera management. Go agents can
// also report Darwin; they take no Swift-specific path here.
//
// SECURITY: this preflight is guidance, not access control. Whether an
// unenrolled device serves its camera is the agent's decision; both agents
// currently accept that risk until devices can be provisioned locally.
func cameraServicePreflight(ctx context.Context, conn *grpcclient.AgentConnection, action cameraAction) error {
	if err := diagnosticContextError(ctx); err != nil {
		return err
	}
	version := diagnosticAgentVersion(ctx, conn)
	if err := diagnosticContextError(ctx); err != nil {
		return err
	}
	if !isSwiftMacAgent(version) {
		return nil
	}
	switch action {
	case cameraRawCapture:
		return fmt.Errorf("Wendy Agent for Mac currently streams H.264 video only")
	case cameraStableIDCapture:
		return fmt.Errorf("Stable V4L2 camera identifiers are not available on macOS")
	case cameraCustomCapture:
		return fmt.Errorf("Custom camera dimensions and frame rates are not yet supported by Wendy Agent for Mac")
	case cameraNetworkManagement:
		return fmt.Errorf("network camera management is not supported by Wendy Agent for macOS")
	}
	return nil
}

func newCameraListCmd() *cobra.Command {
	var refresh, all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List cameras",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			target, err := resolveCameraTargetFn(ctx, IncludeBluetooth())
			if err != nil {
				return err
			}
			defer target.Close()
			if isLiteTarget(target) {
				return listLiteCameras(cmd, target)
			}
			conn, err := connectFromSelectedDevice(target, resolveConfig{})
			if err != nil {
				return err
			}
			if err := cameraServicePreflight(ctx, conn, cameraCapture); err != nil {
				return err
			}

			var devices []*agentpb.VideoDevice
			if refresh {
				// --refresh runs a discovery round on the device before listing, so a
				// camera that just came online shows up without waiting for the
				// agent's own periodic discovery loop.
				// Its listing always includes unpaired cameras; they are filtered
				// here, as for ListVideoDevices below.
				resp, err := conn.VideoService.RefreshCameras(ctx, &agentpb.RefreshCamerasRequest{})
				if err != nil {
					if macErr := macOSBetaUnsupportedFeatureError(ctx, conn.AgentService, err, "Camera listing"); macErr != nil {
						return fmt.Errorf("refreshing cameras: %w", macErr)
					}
					return fmt.Errorf("refreshing cameras: %w", err)
				}
				devices = resp.GetDevices()
			} else {
				// Unpaired cameras are always fetched and filtered here, so the
				// listing can say how many it hid, and an older agent that lists
				// them regardless is shown the same way.
				resp, err := conn.VideoService.ListVideoDevices(ctx, &agentpb.ListVideoDevicesRequest{IncludeUnpaired: true})
				if err != nil {
					if macErr := macOSBetaUnsupportedFeatureError(ctx, conn.AgentService, err, "Camera listing"); macErr != nil {
						return fmt.Errorf("listing cameras: %w", macErr)
					}
					return fmt.Errorf("listing cameras: %w", err)
				}
				devices = resp.GetDevices()
			}

			return renderCameraList(cmd.OutOrStdout(), devices, all, cameraShareRows(ctx, conn))
		},
	}
	cmd.Flags().BoolVar(&refresh, "refresh", false, "Run a discovery round on the device before listing")
	cmd.Flags().BoolVar(&all, "all", false, "Also list network cameras that have no login yet")
	return cmd
}

// renderCameraList prints a camera listing as JSON or a table. Factored out of
// newCameraListCmd's RunE so `camera list` and `camera list --refresh` render
// through identical code no matter which RPC produced the devices.
//
// Network cameras without a login are left out unless all is set: discovery
// finds every ONVIF camera on the networks the device is on, and on a shared
// LAN most belong to someone else. The table says how many it hid.
//
// shares maps a device path to the agent's camera-sharing properties; nil, or
// rows without the share keys (an older agent), leave every status as it was.
func renderCameraList(w io.Writer, devices []*agentpb.VideoDevice, all bool, shares map[string]map[string]string) error {
	hidden := 0
	if !all {
		devices, hidden = withoutUnpairedCameras(devices)
	}
	if jsonOutput {
		if devices == nil {
			devices = []*agentpb.VideoDevice{}
		}
		data, err := json.MarshalIndent(devices, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(data))
		return nil
	}

	if len(devices) == 0 {
		fmt.Fprintln(w, "No cameras found.")
		printHiddenCamerasHint(w, hidden)
		return nil
	}

	headers := []string{"ID", "Type", "Name", "Where", "Status"}
	var rows [][]string
	for _, d := range devices {
		rows = append(rows, []string{
			fmt.Sprintf("%d", d.GetId()),
			transportLabel(d.GetTransport()),
			d.GetName(),
			cameraWhere(d),
			cameraStatus(d, shares),
		})
	}
	fmt.Fprint(w, tui.RenderTable(headers, rows))
	printHiddenCamerasHint(w, hidden)
	return nil
}

// cameraShareRows asks the agent for its camera capability rows and returns
// their properties by device path. Sharing is extra detail, so a failed call
// or an agent without the call returns nil and the list shows today's status.
// JSON output carries no status column, so it makes no call.
func cameraShareRows(ctx context.Context, conn *grpcclient.AgentConnection) map[string]map[string]string {
	if jsonOutput {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	category := "camera"
	resp, err := conn.AgentService.ListHardwareCapabilities(ctx, &agentpb.ListHardwareCapabilitiesRequest{CategoryFilter: &category})
	if err != nil {
		return nil
	}
	rows := make(map[string]map[string]string)
	for _, c := range resp.GetCapabilities() {
		if c.GetDevicePath() != "" {
			rows[c.GetDevicePath()] = c.GetProperties()
		}
	}
	return rows
}

// withoutUnpairedCameras drops network cameras that have no stored login and
// reports how many it dropped.
func withoutUnpairedCameras(devices []*agentpb.VideoDevice) ([]*agentpb.VideoDevice, int) {
	kept := make([]*agentpb.VideoDevice, 0, len(devices))
	for _, d := range devices {
		if d.GetTransport() == agentpb.VideoTransport_VIDEO_TRANSPORT_IP && !d.GetHasCredentials() {
			continue
		}
		kept = append(kept, d)
	}
	return kept, len(devices) - len(kept)
}

func printHiddenCamerasHint(w io.Writer, hidden int) {
	switch {
	case hidden == 1:
		fmt.Fprintln(w, "1 network camera without a login is hidden.")
	case hidden > 1:
		fmt.Fprintf(w, "%d network cameras without a login are hidden.\n", hidden)
	default:
		return
	}
	fmt.Fprintln(w, "Pair one with `wendy device pair`, or list them with `wendy device camera list --all`.")
}

// transportLabel returns a short label for the camera transport column.
// Unknown transports render as "-" so the column stays aligned and the user
// can spot devices the agent could not classify.
func transportLabel(t agentpb.VideoTransport) string {
	switch t {
	case agentpb.VideoTransport_VIDEO_TRANSPORT_USB:
		return "usb"
	case agentpb.VideoTransport_VIDEO_TRANSPORT_CSI:
		return "csi"
	case agentpb.VideoTransport_VIDEO_TRANSPORT_IP:
		return "ip"
	case agentpb.VideoTransport_VIDEO_TRANSPORT_ROS2:
		return "ros2"
	default:
		return "-"
	}
}

// newCameraLoginCmd stores credentials for a network camera on the device.
//
// The password is read from a terminal without echo, or from
// WENDY_CAMERA_PASSWORD when there is no terminal, so scripts and continuous
// integration do not have to drive a prompt. It is never passed as a flag, which
// would put it in the shell history and the process list.
func newCameraLoginCmd() *cobra.Command {
	var username string
	cmd := &cobra.Command{
		Use:    "login <id>",
		Short:  "Store credentials for a network camera",
		Hidden: true,
		Long: "Store the username and password for a network camera on the device.\n\n" +
			"The password is prompted for without echo, or taken from\n" +
			"WENDY_CAMERA_PASSWORD when standard input is not a terminal. It is\n" +
			"stored on the device and never returned by any command.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCameraID(args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			conn, err := connectToAgent(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := cameraServicePreflight(ctx, conn, cameraNetworkManagement); err != nil {
				return err
			}
			password, err := readCameraPassword(cmd, id)
			if err != nil {
				return err
			}

			if _, err := conn.VideoService.SetCameraCredentials(ctx, &agentpb.SetCameraCredentialsRequest{
				DeviceId: id,
				Username: username,
				Password: password,
			}); err != nil {
				return fmt.Errorf("storing camera credentials: %w", err)
			}
			cliLogln("Stored credentials for camera %d.", id)
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "user", "admin", "Camera username")
	return cmd
}

// readCameraPassword prompts on a terminal, or reads the environment variable
// when there is no terminal to prompt on.
func readCameraPassword(cmd *cobra.Command, id uint32) (string, error) {
	if fromEnv := os.Getenv("WENDY_CAMERA_PASSWORD"); fromEnv != "" {
		return fromEnv, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf(
			"no terminal to prompt on; set WENDY_CAMERA_PASSWORD to supply the password for camera %d", id)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Password for camera %d: ", id)
	secret, err := term.ReadPassword(fd)
	fmt.Fprintln(cmd.OutOrStdout())
	if err != nil {
		return "", fmt.Errorf("reading password: %w", err)
	}
	return string(secret), nil
}

// newCameraForgetCmd removes a network camera and its stored credentials.
func newCameraForgetCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "forget <id>",
		Short:  "Remove a network camera and its stored credentials",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCameraID(args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			conn, err := connectToAgent(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := cameraServicePreflight(ctx, conn, cameraNetworkManagement); err != nil {
				return err
			}

			if _, err := conn.VideoService.ForgetCamera(ctx, &agentpb.ForgetCameraRequest{
				DeviceId: id,
			}); err != nil {
				return fmt.Errorf("forgetting camera: %w", err)
			}
			cliLogln("Forgot camera %d.", id)
			return nil
		},
	}
}

// cameraTester is the narrow slice of agentpb.WendyVideoServiceClient that
// runCameraTest needs, so tests can stub the RPC without a real gRPC
// connection.
type cameraTester interface {
	TestCameraCredentials(ctx context.Context, in *agentpb.TestCameraCredentialsRequest, opts ...grpc.CallOption) (*agentpb.TestCameraCredentialsResponse, error)
}

// newCameraTestCmd validates a network camera's stored credentials without
// starting a stream. It exists because `camera view` failing on bad
// credentials is a roundabout way to find that out — it starts a hub and a
// capture pipeline first — and because a camera the operator only suspects
// is misconfigured deserves a direct answer.
func newCameraTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test <id>",
		Short: "Validate a network camera's stored credentials",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseCameraID(args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			conn, err := connectToAgent(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := cameraServicePreflight(ctx, conn, cameraNetworkManagement); err != nil {
				return err
			}

			return runCameraTest(ctx, conn.VideoService, id, cmd.OutOrStdout())
		},
	}
}

// runCameraTest calls TestCameraCredentials and turns the result into either a
// printed confirmation or an actionable error.
//
// A camera with no stored login at all surfaces as a gRPC error (the same
// FailedPrecondition + ErrorInfo{IP_CAMERA_NO_CREDENTIALS} StreamVideo
// returns), so it is routed through cameraStreamDiagnostic and gets the
// established `camera login` hint for free. AUTH_FAILED and UNREACHABLE
// arrive as response data instead — expected outcomes of a credentials test,
// not RPC failures — and are turned into errors here so a non-zero exit
// status reaches the shell.
func runCameraTest(ctx context.Context, client cameraTester, id uint32, out io.Writer) error {
	resp, err := client.TestCameraCredentials(ctx, &agentpb.TestCameraCredentialsRequest{DeviceId: id})
	if err != nil {
		return cameraStreamDiagnostic(err)
	}
	switch resp.GetResult() {
	case agentpb.TestCameraCredentialsResponse_RESULT_OK:
		if detail := resp.GetDetail(); detail != "" {
			fmt.Fprintf(out, "Camera %d: credentials accepted (%s): %s.\n", id, resp.GetAddress(), detail)
		} else {
			fmt.Fprintf(out, "Camera %d: credentials accepted (%s).\n", id, resp.GetAddress())
		}
		return nil
	case agentpb.TestCameraCredentialsResponse_RESULT_AUTH_FAILED:
		return fmt.Errorf("camera %d rejected the stored credentials; run `wendy device camera login %d`: %s",
			id, id, resp.GetDetail())
	case agentpb.TestCameraCredentialsResponse_RESULT_UNREACHABLE:
		return fmt.Errorf("camera %d: %s", id, resp.GetDetail())
	default:
		return fmt.Errorf("camera %d: unexpected test result %v", id, resp.GetResult())
	}
}

// parseCameraID validates a camera ID argument.
func parseCameraID(arg string) (uint32, error) {
	id, err := strconv.ParseUint(arg, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid camera id %q; see `wendy device camera list`", arg)
	}
	return uint32(id), nil
}

func newCameraViewCmd() *cobra.Command {
	return newCameraStreamCmd("view", false)
}

// newCameraWatchCmd is a hidden alias for "view". It just works for muscle
// memory but is kept out of help so the listed subcommands stay focused.
func newCameraWatchCmd() *cobra.Command {
	return newCameraStreamCmd("watch", true)
}

var resolveCameraTargetFn = resolveTarget

// h264RecoveryFeature is advertised by agents whose video pump resumes at a
// decodable picture after it skips video for a slow viewer.
const h264RecoveryFeature = "video-h264-recovery"

// liveVideoConnection returns the connection an encoded viewer streams on.
// A connection dialed for live video makes the agent skip video early when
// the link falls behind, which only an agent with recovery survives. Check
// on the connection itself, once it is up: the tunnel can take longer to
// open than the version check allows.
func liveVideoConnection(ctx context.Context, target *SelectedDevice, conn *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	if conn.DialStandard == nil {
		return conn, nil
	}
	setup, cancel := context.WithTimeout(ctx, cloudAgentConnectTimeout)
	ready := awaitChannelReady(setup, conn.Conn) == nil
	cancel()
	if ready {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		version, err := conn.AgentService.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
		cancel()
		if err == nil && agentVersionHasFeature(version, h264RecoveryFeature) {
			conn.CacheAgentVersion(version)
			return conn, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return standardCameraConnection(ctx, target, conn)
}

// relaySlotWait bounds how long a replacement connection waits for the relay
// to release the tunnel it replaces.
const relaySlotWait, relaySlotRetryDelay = 3 * time.Second, 100 * time.Millisecond

// standardCameraConnection replaces a live video connection. It closes the
// old tunnel first so the viewer never holds two relay sessions. Closing does
// not wait for the relay to release that session, so a relay with no other
// room can refuse the replacement for a moment.
func standardCameraConnection(ctx context.Context, target *SelectedDevice, conn *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	dial := conn.DialStandard
	conn.Close()
	deadline := time.Now().Add(relaySlotWait)
	for {
		next, err := dial(ctx)
		if err != nil {
			return nil, err
		}
		// Past the deadline the caller's next request reports the refusal.
		if !relayRefusedAsFull(ctx, next) || !time.Now().Before(deadline) {
			target.Agent = next
			return next, nil
		}
		next.Close()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(relaySlotRetryDelay):
		}
	}
}

// relayRefusedAsFull reports whether the relay refused conn's tunnel for lack
// of capacity. Any other outcome, a working connection included, is false.
func relayRefusedAsFull(ctx context.Context, conn *grpcclient.AgentConnection) bool {
	setup, cancel := context.WithTimeout(ctx, cloudAgentConnectTimeout)
	defer cancel()
	if !errors.Is(awaitChannelReady(setup, conn.Conn), errChannelNotReady) {
		return false
	}
	// A failed channel ends a request at once with the tunnel's verdict.
	_, err := conn.AgentService.GetAgentVersion(setup, &agentpb.GetAgentVersionRequest{})
	if err == nil {
		return false
	}
	verdict, ok := clouddefaults.ExplainTunnelClose(err.Error())
	return ok && strings.HasSuffix(verdict, "("+codes.ResourceExhausted.String()+")")
}

// newCameraStreamCmd builds the camera streaming command under the given name.
// "view" is the canonical, listed command; "watch" reuses the same logic as a
// hidden alias.
func newCameraStreamCmd(use string, hidden bool) *cobra.Command {
	var deviceID, width, height, fps uint32
	var stableID string
	var toStdout, raw, nonInteractive bool

	cmd := &cobra.Command{
		Use:    use,
		Hidden: hidden,
		Short:  "Stream video from a device camera",
		Long:   "Stream video from a device camera. On Wendy Lite, the highest supported resolution is selected when the available modes belong to one camera input. Use --id or --width and --height to select another mode.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if raw && !toStdout {
				// Raw frames are bytes for a program, not a picture for a window.
				return fmt.Errorf("--raw writes whole uncompressed frames and needs --stdout")
			}
			if stableID != "" && cmd.Flags().Changed("id") {
				return fmt.Errorf("--id and --stable-id both name a camera; pass one")
			}
			// Camera streaming stays off the session broker: the proxy hop
			// adds a second set of flow-control windows between device and
			// viewer, and view latency is a fought-for property here (the
			// #762–#764 latency work). Like watch, the stream also holds one
			// connection for its whole lifetime, so reuse saves nothing after
			// the first frame.
			opts := []resolveOption{DisableSessionBroker(), IncludeBluetooth()}
			if nonInteractive {
				opts = append(opts, NonInteractive(), SuppressUpdateCheck(), SuppressProvisioningHint())
			}
			resolveCtx := ctx
			if !raw {
				resolveCtx = withLiveVideo(ctx)
			}
			target, err := resolveCameraTargetFn(resolveCtx, opts...)
			if err != nil {
				return err
			}
			defer target.Close()
			if isLiteTarget(target) {
				return viewLiteCamera(cmd, target, liteCameraOptions{
					id: deviceID, idSet: cmd.Flags().Changed("id"), stableID: stableID,
					width: width, height: height, fps: fps,
					stdout: toStdout, raw: raw, nonInteractive: nonInteractive,
				})
			}
			conn, err := connectFromSelectedDevice(target, resolveConfig{suppressProvisioningHint: nonInteractive})
			if err != nil {
				return err
			}
			if conn, err = liveVideoConnection(ctx, target, conn); err != nil {
				return err
			}
			captureAction := cameraCapture
			switch {
			case raw:
				captureAction = cameraRawCapture
			case stableID != "":
				captureAction = cameraStableIDCapture
			case width != 0 || height != 0 || fps != 0:
				captureAction = cameraCustomCapture
			}
			if err := cameraServicePreflight(ctx, conn, captureAction); err != nil {
				return err
			}

			// --stable-id addresses the camera by its stable udev identity and
			// is resolved by the AGENT at request time. --id is the boot-order
			// number, so a value written down yesterday can name a different
			// camera today; --stable-id cannot. When it is given the picker
			// below is skipped, because the camera has already been named
			// exactly.
			if stableID == "" && !cmd.Flags().Changed("id") {
				listed, err := conn.VideoService.ListVideoDevices(ctx, &agentpb.ListVideoDevicesRequest{})
				if err != nil {
					return fmt.Errorf("listing cameras: %w", err)
				}
				var picker cameraPicker
				if !nonInteractive && isInteractiveTerminal() {
					picker = pickCamera
				}
				chosen, err := resolveCameraID(listed.GetDevices(), deviceID, false, picker)
				if err != nil {
					return err
				}
				deviceID = chosen
			}

			codec := agentpb.VideoCodec_VIDEO_CODEC_H264
			if raw {
				codec = agentpb.VideoCodec_VIDEO_CODEC_RAW
			}
			req := &agentpb.StreamVideoRequest{
				DeviceId:  deviceID,
				StableId:  stableID,
				Width:     width,
				Height:    height,
				Framerate: fps,
				Codec:     codec,
			}
			// The checked connection can end, for instance while the producer
			// restarts or the user types a password. Whatever answers next was
			// not checked, so the next request moves to a standard connection.
			current := func() (*grpcclient.AgentConnection, error) {
				if conn.DialStandard != nil && conn.Conn.GetState() != connectivity.Ready {
					next, err := standardCameraConnection(ctx, target, conn)
					if err != nil {
						return nil, err
					}
					conn = next
				}
				return conn, nil
			}
			startStream := func() (videoStream, error) {
				conn, err := current()
				if err != nil {
					return nil, err
				}
				return conn.VideoService.StreamVideo(ctx, req)
			}
			resolveCredentials := func(needsLogin uint32) error {
				cwd, cwdErr := os.Getwd()
				if cwdErr != nil {
					cwd = "."
				}
				return resolveCameraCredentials(ctx, cmd,
					func(c context.Context, r *agentpb.SetCameraCredentialsRequest) error {
						conn, err := current()
						if err != nil {
							return err
						}
						_, err = conn.VideoService.SetCameraCredentials(c, r)
						return err
					}, needsLogin, cwd, cameraPromptAllowed(nonInteractive))
			}

			// Server-streaming status errors normally arrive on the first Recv,
			// not while constructing the stream. Wrap both phases so a missing IP
			// camera login is resolved and retried exactly once wherever gRPC
			// surfaces it. Local cameras never take this path.
			open := func() (videoStream, error) {
				stream, err := streamVideoWithCredentialRetry(startStream, resolveCredentials)
				if err != nil {
					return nil, err
				}
				return &cameraDiagnosticStream{videoStream: stream}, nil
			}
			play := func(stream videoStream) error {
				if toStdout {
					return pipeVideoToStdout(stream, cmd.OutOrStdout())
				}
				return playVideoWithGStreamer(ctx, stream, !nonInteractive)
			}
			return streamCameraRejoiningRestarts(ctx, open, play)
		},
	}

	cmd.Flags().Uint32Var(&deviceID, "id", 0, "Camera device ID, or SensorLink channel ID on Wendy Lite")
	cmd.Flags().StringVar(&stableID, "stable-id", "",
		"Camera stable `id` from 'camera list --json'; survives reboots and re-plugging")
	cmd.Flags().Uint32Var(&width, "width", 0, "Frame width (0 = device default)")
	cmd.Flags().Uint32Var(&height, "height", 0, "Frame height (0 = device default)")
	cmd.Flags().Uint32Var(&fps, "fps", 0, "Framerate (0 = device default)")
	cmd.Flags().BoolVar(&toStdout, "stdout", false, "Pipe encoded video to stdout instead of opening a window (codec: H.264, VP8/WebM, or Wendy Lite MJPEG)")
	cmd.Flags().BoolVar(&raw, "raw", false, "With --stdout: write the camera's uncompressed capture frames (one whole frame per message, layout printed to stderr) instead of encoded video. Only cameras captured in a raw pixel format offer this; viewers of the same camera keep receiving H.264.")
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Disable terminal prompts and automatic installs; select a camera with --id or --stable-id when several are available")

	return cmd
}

// cameraRejoinDelay is how long the viewer waits before rejoining a camera
// whose producer the agent restarted (for an episode capture, or for an app
// that started sharing the camera). It is a pause, not a backoff:
// the replacement producer is started by the agent as part of the same
// takeover, so the camera is normally back within one pipeline start. The wait
// only keeps the client from arriving before the new hub exists.
const cameraRejoinDelay = 500 * time.Millisecond

// cameraRejoinAttempts bounds the rejoins one `camera view` will make. A
// takeover is a rare event (a campaign trigger, or an app starting to share
// the camera); a stream that keeps being restarted means something on the
// device keeps taking the camera over, and saying so beats reconnecting
// forever in a loop the operator has to notice and break.
const cameraRejoinAttempts = 5

// streamCameraRejoiningRestarts plays a camera stream, rejoining when the
// agent ends it because it restarted the producer: an episode capture took the
// camera over, or an app started sharing it. The agent's message names which.
//
// The agent's capture policy takes a camera over only from viewers that
// asserted no stream parameters, and `wendy camera view` with no --width,
// --height or --fps is exactly such a viewer. The stream is deliberately ended
// rather than spliced, because a new producer means a new sequence parameter
// set and a decoder handed both in one timeline produces garbage. Ending it is
// therefore right; leaving the operator staring at a dead window is not, so
// the viewer rejoins the replacement stream and says that it did.
func streamCameraRejoiningRestarts(ctx context.Context, open func() (videoStream, error), play func(videoStream) error) error {
	for attempt := 0; ; attempt++ {
		stream, err := open()
		if err != nil {
			return fmt.Errorf("starting video stream: %w", cameraStreamDiagnostic(err))
		}
		if attempt == 0 {
			cliLogln("Streaming video (Ctrl+C to stop)...")
		}
		err = play(stream)
		if !streamreason.Has(err, streamreason.CameraProducerRestarted) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt+1 >= cameraRejoinAttempts {
			return fmt.Errorf("camera producer was restarted %d times in a row; something on the device keeps taking the camera over "+
				"(a recording, or an app starting to share it), so try again later: %w",
				cameraRejoinAttempts, err)
		}
		cliLogln("The agent restarted the camera producer; rejoining the new stream...")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cameraRejoinDelay):
		}
	}
}

// videoStream is the receive side of the StreamVideo gRPC stream.
type videoStream interface {
	Recv() (*agentpb.VideoFrame, error)
}

type cameraDiagnosticStream struct{ videoStream }

func (s *cameraDiagnosticStream) Recv() (*agentpb.VideoFrame, error) {
	frame, err := s.videoStream.Recv()
	if err != nil {
		return nil, cameraStreamDiagnostic(err)
	}
	return frame, nil
}

// cameraStreamDiagnostic turns machine-readable agent errors into the action the
// operator should take. Every reason the agent can attach names its own fix.
func cameraStreamDiagnostic(err error) error {
	info := streamreason.Info(err)
	if info == nil {
		return err
	}
	switch info.GetReason() {
	case streamreason.TegraFirmwareMismatch:
		rootfs, boot := info.GetMetadata()["rootfs_l4t"], info.GetMetadata()["boot_firmware_l4t"]
		return fmt.Errorf("Jetson CSI camera is unavailable because the rootfs (%s) and boot firmware (%s) are from different L4T families. Run `wendy os install`, choose this Jetson, and perform full USB recovery (do not use --rootfs-only)", rootfs, boot)
	case streamreason.IPCameraNoCredentials:
		id := info.GetMetadata()["device_id"]
		return fmt.Errorf("camera %s has no stored credentials. Run `wendy device camera login %s`", id, id)
	case streamreason.CameraInUse:
		device := info.GetMetadata()["device"]
		if hint := info.GetMetadata()["hint"]; hint != "" {
			// The agent knows what is likely holding the node -- on a
			// RealSense, a vendor-SDK app or its own depth capture -- and the
			// generic wording would leave the operator guessing.
			return fmt.Errorf("camera %s is held on this device and could not be shared. %s. Stop whichever is running, then retry", device, hint)
		}
		return fmt.Errorf("camera %s is held by another application on this device and could not be shared with it. Stop the app holding it, then retry", device)
	case streamreason.RequirementUnmet:
		// The agent already wrote the sentence naming each missing property and
		// why. Repeating it here would only make it longer; what the operator
		// gains is the flag to drop, spelled exactly as it is typed.
		return fmt.Errorf("%s. Drop --require %s to stream without it, or use a camera that provides it (`wendy device camera frames --list`)",
			status.Convert(err).Message(), info.GetMetadata()["missing"])
	case streamreason.CalibratedSourceUnavailable, streamreason.FrameTooLarge:
		// The agent's sentence already names the source, the cause and the fix.
		return fmt.Errorf("%s", status.Convert(err).Message())
	}
	return err
}

func pipeVideoToStdout(stream videoStream, w io.Writer) error {
	announcedRaw := false
	for {
		frame, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("receiving video: %w", err)
		}
		if f := frame.GetRawFormat(); f != nil && !announcedRaw {
			// Once, on stderr: stdout is the frame bytes, and the reader needs
			// the geometry to slice them.
			announcedRaw = true
			cliLogln("raw frames: %dx%d %s, %d bytes per line, %d bytes per frame",
				f.GetWidth(), f.GetHeight(), f.GetFourcc(), f.GetBytesPerLine(),
				f.GetBytesPerLine()*f.GetHeight())
		}
		if _, err := w.Write(frame.GetData()); err != nil {
			return fmt.Errorf("writing video data: %w", err)
		}
	}
}

// playVideoWithGStreamer spawns gst-launch-1.0 and feeds it the video stream via stdin.
// It peeks the first frame to determine the codec, then starts the matching decoder pipeline.
func playVideoWithGStreamer(ctx context.Context, stream videoStream, allowInstallPrompt bool) error {
	// Peek the first frame before checking local playback dependencies. Server-
	// streaming RPCs can surface Unimplemented only on Recv(), and that remote
	// unsupported error is more actionable than a missing local GStreamer binary.
	first, err := stream.Recv()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return fmt.Errorf("receiving video: %w", err)
	}
	codec := first.GetCodec()
	return playCameraPipeline(ctx, playbackPipelineArgs(codec), allowInstallPrompt, func(w io.Writer) error {
		return feedGStreamer(ctx, stream, first, codec, w)
	})
}

// playCameraPipeline owns the player process for both agent and SensorLink streams.
func playCameraPipeline(ctx context.Context, pipeline []string, allowInstallPrompt bool, feed func(io.Writer) error) error {
	var err error
	var gstPath string
	if allowInstallPrompt {
		gstPath, err = ensureGSTLaunch(ctx)
	} else {
		gstPath, err = resolveGSTLaunch()
	}
	if err != nil {
		return err
	}

	stderr := &playerStderr{out: os.Stderr}
	gst := exec.CommandContext(ctx, gstPath, pipeline...)
	gst.Stderr = stderr
	// Wait copies stderr until every holder of the pipe has closed it, which
	// includes helpers the player started (gst-plugin-scanner); bound that.
	gst.WaitDelay = playerOutputDelay

	stdinPipe, err := gst.StdinPipe()
	if err != nil {
		return fmt.Errorf("creating GStreamer stdin pipe: %w", err)
	}
	stdin := &playerInput{w: stdinPipe}

	if err := gst.Start(); err != nil {
		return fmt.Errorf("starting GStreamer: %w", err)
	}
	playerExited := make(chan struct{})
	var playerErr error
	go func() {
		playerErr = gst.Wait()
		stderr.flush()
		close(playerExited)
	}()
	defer func() {
		stdinPipe.Close()  //nolint:errcheck — signal EOF to GStreamer before killing
		gst.Process.Kill() //nolint:errcheck
		<-playerExited
	}()

	done := make(chan error, 1)
	go func() { done <- feed(stdin) }()

	select {
	case err := <-done:
		if err != nil && stdin.failed.Load() {
			// Writing fails as soon as the player is gone, which can be
			// noticed before its exit is. Report why it went instead.
			select {
			case <-playerExited:
				return playerExitResult(ctx, playerErr, stderr)
			case <-time.After(playerOutputDelay):
			}
		}
		return err
	case <-ctx.Done():
		return nil
	case <-playerExited:
		return playerExitResult(ctx, playerErr, stderr)
	}
}

// playerOutputDelay bounds how long playback waits, once the player has
// exited, for the rest of its output and for its exit to be observed.
const playerOutputDelay = time.Second

// playerExitResult reports how the player process ended. Closing the player
// window is how the viewer stops watching, so like Ctrl+C it is not a failure.
func playerExitResult(ctx context.Context, err error, stderr *playerStderr) error {
	if ctx.Err() != nil {
		return nil
	}
	if stderr.closedWindow() {
		cliLogln("Player window closed.")
		return nil
	}
	// ErrWaitDelay alone means the player exited cleanly but a helper it
	// started still held its stderr.
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("GStreamer exited: %w", err)
	}
	return nil
}

// playerWindowClosedErrors are the errors GStreamer's video sinks post when
// their window is closed: glimagesink (macOS, and some Linux desktops) says
// "Quit requested"; xvimagesink, ximagesink and waylandsink on Linux and the
// Direct3D sinks on Windows say "Output window was closed". gst-launch-1.0
// prints the error as "ERROR: from element <path>: <message>" and exits with
// the same status as for a real failure, so this text is the only way to tell
// a closed window from a broken player.
var playerWindowClosedErrors = []string{"Quit requested", "Output window was closed"}

// isPlayerWindowClosedError reports whether a line of player output is the
// error a video sink posts when its window is closed. Only the message is
// matched: gst-launch-1.0 translates its "ERROR: from element" prefix.
func isPlayerWindowClosedError(line string) bool {
	line = strings.TrimRight(line, "\r\n")
	for _, msg := range playerWindowClosedErrors {
		if strings.HasSuffix(line, ": "+msg) {
			return true
		}
	}
	return false
}

// playerStderr forwards the player's stderr line by line, except for the
// error report GStreamer prints after the window is closed: that report (the
// error, its debug details and the shutdown that follows) describes the viewer
// stopping, not a fault, and the CLI says so in a line of its own.
type playerStderr struct {
	out io.Writer

	mu           sync.Mutex
	partial      []byte
	windowClosed bool
}

func (p *playerStderr) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partial = append(p.partial, b...)
	for {
		i := bytes.IndexByte(p.partial, '\n')
		if i < 0 {
			break
		}
		p.forward(p.partial[:i+1])
		p.partial = p.partial[i+1:]
	}
	return len(b), nil
}

// flush forwards a final line the player left unterminated.
func (p *playerStderr) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.partial) > 0 {
		p.forward(p.partial)
		p.partial = nil
	}
}

func (p *playerStderr) forward(line []byte) {
	if !p.windowClosed && isPlayerWindowClosedError(string(line)) {
		p.windowClosed = true
	}
	if !p.windowClosed {
		p.out.Write(line) //nolint:errcheck — losing the terminal must not stop playback
	}
}

func (p *playerStderr) closedWindow() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.windowClosed
}

// playerInput is the player's stdin, remembering whether a write failed.
type playerInput struct {
	w      io.Writer
	failed atomic.Bool
}

func (p *playerInput) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if err != nil {
		p.failed.Store(true)
	}
	return n, err
}

func feedGStreamer(ctx context.Context, stream videoStream, first *agentpb.VideoFrame, codec agentpb.VideoCodec, stdin io.Writer) error {
	if codec == agentpb.VideoCodec_VIDEO_CODEC_VP8 {
		if _, err := stdin.Write(first.GetData()); err != nil {
			return fmt.Errorf("writing to GStreamer: %w", err)
		}
		for {
			frame, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("receiving video: %w", err)
			}
			if _, err := stdin.Write(frame.GetData()); err != nil {
				return fmt.Errorf("writing to GStreamer: %w", err)
			}
		}
	}

	// H.264: receive frames into a buffer that keeps only the most recent
	// keyframe onward while the writer is behind, then write the freshest
	// available bytes to GStreamer.
	feed := newH264FeedBuffer()
	feed.push(first.GetData())
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				feed.close(err)
				return
			}
			feed.push(frame.GetData())
		}
	}()

	for {
		data, err, done := feed.take(ctx)
		if len(data) > 0 {
			if _, werr := stdin.Write(data); werr != nil {
				return fmt.Errorf("writing to GStreamer: %w", werr)
			}
		}
		if done {
			// If our caller cancelled the context (Ctrl+C / shutdown), treat any
			// resulting stream error as a clean exit.
			if ctx.Err() != nil {
				return nil
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("receiving video: %w", err)
			}
			return nil
		}
	}
}

type h264FeedBuffer struct {
	mu     sync.Mutex
	buf    []byte
	err    error
	closed bool
	signal chan struct{} // buffered (cap 1); a value means buf/closed changed
}

func newH264FeedBuffer() *h264FeedBuffer {
	return &h264FeedBuffer{signal: make(chan struct{}, 1)}
}

// wake delivers a non-blocking notification to a waiting take.
func (b *h264FeedBuffer) wake() {
	select {
	case b.signal <- struct{}{}:
	default:
	}
}

// push appends a frame's bytes, then drops any not-yet-taken backlog ahead of
// the most recent keyframe so the consumer never receives stale video.
func (b *h264FeedBuffer) push(data []byte) {
	b.mu.Lock()
	b.buf = append(b.buf, data...)
	if off, ok := lastKeyframeOffset(b.buf); ok && off > 0 {
		b.buf = b.buf[off:]
	}
	b.mu.Unlock()
	b.wake()
}

// close marks the stream finished; err is the terminating error (io.EOF on a
// clean end).
func (b *h264FeedBuffer) close(err error) {
	b.mu.Lock()
	b.err, b.closed = err, true
	b.mu.Unlock()
	b.wake()
}

// take blocks until buffered bytes, stream termination, or context
// cancellation. It returns the buffered bytes (clearing them from the buffer);
// done is true once the stream has ended and all bytes have been taken, with
// err the terminating error (nil or io.EOF on a clean end, nil on cancellation).
func (b *h264FeedBuffer) take(ctx context.Context) (data []byte, err error, done bool) {
	for {
		b.mu.Lock()
		if len(b.buf) > 0 {
			data, b.buf = b.buf, nil
			b.mu.Unlock()
			return data, nil, false
		}
		if b.closed {
			err = b.err
			b.mu.Unlock()
			return nil, err, true
		}
		b.mu.Unlock()

		select {
		case <-b.signal:
		case <-ctx.Done():
			return nil, nil, true
		}
	}
}

// H.264 NAL unit types relevant to keyframe detection (ITU-T H.264 Table 7-1).
const (
	h264NalTypeIDR = 5 // coded slice of an IDR picture
	h264NalTypeSPS = 7 // sequence parameter set
)

func nextStartCode(data []byte, from int) (codeStart, headerIdx int, found bool) {
	for i := from; i+2 < len(data); i++ {
		if data[i] == 0x00 && data[i+1] == 0x00 && data[i+2] == 0x01 {
			cs := i
			if cs > 0 && data[cs-1] == 0x00 {
				cs--
			}
			return cs, i + 3, true
		}
	}
	return 0, 0, false
}

// lastKeyframeOffset scans Annex-B H.264 data and returns the byte offset of
// the start code that begins the most recent keyframe access unit — the SPS
// preceding the IDR (the agent repeats SPS/PPS before every keyframe via
// h264parse config-interval=-1), or the first IDR slice when no SPS precedes it
// in this data. A keyframe picture is frequently coded as several IDR slices
// (e.g. x264enc tune=zerolatency uses sliced threads); those slices form one
// access unit, so only the first slice — not each one — marks a keyframe.
// found is false when data contains no keyframe.
func lastKeyframeOffset(data []byte) (offset int, found bool) {
	sps := -1             // start code of an SPS not yet consumed by a keyframe
	inIDRPicture := false // within a run of IDR slice NALs forming one picture
	for i := 0; ; {
		codeStart, headerIdx, ok := nextStartCode(data, i)
		if !ok || headerIdx >= len(data) {
			break
		}
		nalType := data[headerIdx] & 0x1F
		switch nalType {
		case h264NalTypeSPS:
			sps = codeStart
		case h264NalTypeIDR:
			if !inIDRPicture {
				// First slice of a keyframe access unit.
				if sps >= 0 {
					offset = sps
				} else {
					offset = codeStart
				}
				found = true
				inIDRPicture = true
				sps = -1
			}
		}
		// A non-IDR NAL ends the current IDR picture's run of slices.
		if nalType != h264NalTypeIDR {
			inIDRPicture = false
		}
		i = headerIdx
	}
	return offset, found
}

func playbackPipelineArgs(codec agentpb.VideoCodec) []string {
	switch codec {
	case agentpb.VideoCodec_VIDEO_CODEC_VP8:
		// Server sends VP8 in a WebM container (webmmux streamable=true).
		// The leaky queue after matroskademux drops whole frames when decode
		// falls behind, draining an encoded-side backlog instead of playing
		// through it; the queue after the decoder absorbs display-sink jitter.
		return []string{
			"fdsrc", "fd=0",
			"!", "matroskademux",
			"!", "queue", "max-size-buffers=2", "leaky=downstream",
			"!", "vp8dec",
			"!", "videoconvert",
			"!", "queue", "max-size-buffers=1", "leaky=downstream",
			"!", "autovideosink", "sync=false",
		}
	default: // H264
		// fdsrc emits untyped buffers (no caps); h264parse needs video/x-h264.
		// A bare "video/x-h264" capsfilter here cannot bridge that gap: the
		// capsfilter must fixate caps onto the untyped buffers, but video/x-h264
		// alone is unfixed (width/height/framerate are template ranges), so it
		// fails with "Output caps are unfixed" and the pipeline won't preroll.
		// typefind inspects the actual bytes, detects the H.264 start codes, and
		// sets fixed content-derived caps; h264parse then auto-detects whether
		// the stream is Annex B byte-stream or length-prefixed AVC.
		//
		// The leaky queue between h264parse and the decoder drops whole access
		// units when decode cannot keep up, so an encoded-side backlog drains
		// by dropping rather than playing through. max-threads=1 removes
		// avdec_h264's frame-threading output delay (~thread-count frames).
		return []string{
			"fdsrc", "fd=0",
			"!", "typefind",
			"!", "h264parse",
			"!", "queue", "max-size-buffers=2", "leaky=downstream",
			"!", "avdec_h264", "max-threads=1",
			"!", "videoconvert",
			"!", "queue", "max-size-buffers=1", "leaky=downstream",
			"!", "autovideosink", "sync=false",
		}
	}
}
