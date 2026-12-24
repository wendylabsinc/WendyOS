package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type enrollmentNetworkKey struct{}

// The enroll command records the selected transport so it can report USB
// enrollment after verifying the issued identity. Other callers use direct PKI.
type enrollmentNetwork struct {
	useUSB    bool
	proxyPort uint16
	assetID   string // the Cloud asset a fresh USB enrollment reserved
}

func enrollmentNetworkFrom(ctx context.Context) *enrollmentNetwork {
	n, _ := ctx.Value(enrollmentNetworkKey{}).(*enrollmentNetwork)
	return n
}

type usbEnrollmentRoute struct {
	peer   peer.Peer
	staged string
}

var (
	pickEnrollmentNetwork = pickFromItems
	confirmEnrollmentUSB  = func() (bool, error) {
		return tui.ConfirmDefaultYes("Use this computer's internet connection to enroll over USB?")
	}
	// usbEnrollmentTimeout bounds each agent call that enrolls through the proxy.
	usbEnrollmentTimeout  = 4 * time.Minute
	errOfflineUnsupported = errors.New("this agent does not support --offline enrollment. Update the agent and connect over USB Ethernet")
)

func resolveEnrollmentNetwork(ctx context.Context, conn *grpcclient.AgentConnection, directory string) (*usbEnrollmentRoute, error) {
	network := enrollmentNetworkFrom(ctx)
	if network == nil {
		return nil, cloudenroll.CheckDeviceInternet(ctx, conn.Conn, directory)
	}
	interactive := !jsonOutput && isInteractiveTerminal()
	if network.useUSB {
		return checkUSBEnrollmentRoute(ctx, conn)
	}

	online, err := cloudenroll.DeviceInternetStatus(ctx, conn.Conn, directory)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		// Older agents may lack the uplink check. Keep offering Wi-Fi
		// setup when they report a disconnected adapter.
		if !online && interactive {
			return nil, enrollAfterWifiOffer(ctx, conn, directory, nil)
		}
		return nil, nil
	}
	if !errors.Is(err, cloudenroll.ErrDeviceOffline) {
		return nil, err
	}

	route, err := checkUSBEnrollmentRoute(ctx, conn)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// USB is unavailable, so keep the direct-route handling. The agent
		// can refuse USB, for example while a staged handoff needs recovery.
		offline := cloudenroll.ErrDeviceOffline
		if !errors.Is(err, errOfflineUnsupported) && status.Code(err) != codes.PermissionDenied {
			offline = withNextSteps(offline, "USB enrollment is unavailable: "+usbUnavailableReason(err))
		}
		if !interactive {
			return nil, offline
		}
		return nil, enrollAfterWifiOffer(ctx, conn, directory, offline)
	}
	if !interactive {
		return nil, withNextSteps(cloudenroll.ErrDeviceOffline, "To use this computer's connection, rerun the enrollment command with --offline.")
	}
	useUSB, err := chooseEnrollmentNetwork(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !useUSB {
		return nil, cloudenroll.CheckDeviceInternet(ctx, conn.Conn, directory)
	}
	network.useUSB = true
	return route, nil
}

// A Wi-Fi attempt can change the route. Otherwise the initial preflight still applies.
func enrollAfterWifiOffer(ctx context.Context, conn *grpcclient.AgentConnection, directory string, initial error) error {
	attempted, err := offerEnrollmentWifi(ctx, conn)
	if err != nil {
		return err
	}
	if !attempted {
		return initial
	}
	return cloudenroll.CheckDeviceInternet(ctx, conn.Conn, directory)
}

// usbUnavailableReason is the agent's own message without the RPC framing.
func usbUnavailableReason(err error) string {
	var rpc interface{ GRPCStatus() *status.Status }
	if errors.As(err, &rpc) {
		return rpc.GRPCStatus().Message()
	}
	return err.Error()
}

func checkUSBEnrollmentRoute(ctx context.Context, conn *grpcclient.AgentConnection) (*usbEnrollmentRoute, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	agent := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn)
	observed, staged, err := offlineEnrollmentStatus(ctx, agent)
	if err != nil {
		return nil, err
	}
	return &usbEnrollmentRoute{peer: observed, staged: staged}, nil
}

func chooseEnrollmentNetwork(ctx context.Context, conn *grpcclient.AgentConnection) (bool, error) {
	wifi := enrollmentWifiAvailable(ctx, conn)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !wifi {
		yes, err := confirmEnrollmentUSB()
		if errors.Is(err, tui.ErrCancelled) || (err == nil && !yes) {
			return false, ErrUserCancelled
		}
		return yes, err
	}
	choice, err := pickEnrollmentNetwork("How would you like to connect this device for enrollment?", []tui.PickerItem{
		{Name: "Use this computer's internet connection over USB", Value: "usb", SortKey: "1"},
		{Name: "Set up Wi-Fi on the device", Value: "wifi", SortKey: "2"},
		{Name: "Cancel", Value: "cancel", SortKey: "3"},
	})
	if err != nil {
		return false, err
	}
	switch choice {
	case "usb":
		return true, nil
	case "wifi":
		return false, configureEnrollmentWifi(ctx, conn)
	default:
		return false, ErrUserCancelled
	}
}

// offlineEnrollmentStatus negotiates support before making a Cloud
// reservation and obtains the peer addresses from the actual RPC transport.
// The agent advertises the capability only on its USB gadget interface.
func offlineEnrollmentStatus(ctx context.Context, agent agentpbv2.WendyProvisioningServiceClient, args ...string) (peer.Peer, string, error) {
	var headers metadata.MD
	var observed peer.Peer
	ctx = metadata.AppendToOutgoingContext(ctx, enrollmentproxy.VersionHeader, enrollmentproxy.Version)
	ctx = metadata.AppendToOutgoingContext(ctx, args...)
	resp, err := agent.IsProvisioned(ctx, &agentpbv2.IsProvisionedRequest{}, grpc.Header(&headers), grpc.Peer(&observed))
	if err != nil {
		return observed, "", fmt.Errorf("checking USB enrollment: %w", err)
	}
	if resp.GetProvisioned() != nil {
		return observed, "", fmt.Errorf("device is already enrolled; no new enrollment was started")
	}
	if v := headers.Get(enrollmentproxy.VersionHeader); len(v) != 1 || v[0] != enrollmentproxy.Version {
		return observed, "", errOfflineUnsupported
	}
	staged := headers.Get(enrollmentproxy.StagedDeviceHeader)
	if len(staged) > 1 {
		return observed, "", fmt.Errorf("agent returned ambiguous staged enrollment state")
	}
	if len(staged) == 1 {
		return observed, staged[0], nil
	}
	return observed, "", nil
}

func prepareOfflineEnrollment(ctx context.Context, agent agentpbv2.WendyProvisioningServiceClient, observed peer.Peer, staged, directory string) (context.Context, error) {
	local, _ := observed.LocalAddr.(*net.TCPAddr)
	remote, _ := observed.Addr.(*net.TCPAddr)
	requestedPort := enrollmentNetworkFrom(ctx).proxyPort
	bind, err := cloudenroll.StartUSBProxy(ctx, local, remote, directory, requestedPort)
	if err != nil {
		return nil, err
	}
	port := strconv.Itoa(bind.Port)
	check, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, current, err := offlineEnrollmentStatus(check, agent,
		enrollmentproxy.PortHeader, port, enrollmentproxy.DirectoryHeader, directory)
	if err != nil {
		if status.Code(err) != codes.Unavailable {
			return nil, err
		}
		device := &net.IPAddr{IP: remote.IP, Zone: remote.Zone}
		err = fmt.Errorf("USB proxy at %s for device %s: %w", bind, device, err)
		return nil, withNextSteps(err, "If the host firewall blocks the USB connection, allow that device to reach the proxy over TCP.")
	}
	if current != staged {
		return nil, fmt.Errorf("staged enrollment changed while checking the USB proxy. Check the device's enrollment status")
	}
	return metadata.AppendToOutgoingContext(ctx, enrollmentproxy.VersionHeader, enrollmentproxy.Version, enrollmentproxy.PortHeader, port), nil
}
