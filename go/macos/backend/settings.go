package backend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type NetworkSettings struct {
	Topology                                    *pb.LocalMeshTopology
	TopologyError                               string
	WiFi                                        *pb.GetWiFiStatusResponse
	Networks                                    []*pb.ListWiFiNetworksResponse_WiFiNetwork
	Known                                       []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork
	Mesh                                        *pb.LocalMeshStatus
	WiFiError, ScanError, KnownError, MeshError string
}

type liteMeshConnection interface {
	GetNetStatus(time.Duration) (*litepb.WendyComNetStatus, error)
	SetNetConfig(*litepb.WendyComNetConfig, time.Duration) (*litepb.WendyComNetStatus, error)
}

func (b *Backend) NetworkSettings(session uint64) (NetworkSettings, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return NetworkSettings{}, errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return NetworkSettings{}, err
	}
	if b.lite != nil {
		client, ok := b.lite.(liteMeshConnection)
		if !ok {
			return NetworkSettings{}, errors.New("mesh settings are unavailable on this connection")
		}
		status, err := client.GetNetStatus(10 * time.Second)
		if err != nil {
			return NetworkSettings{}, err
		}
		if status.GetDesired() == nil {
			return NetworkSettings{}, errors.New("device returned no saved mesh settings")
		}
		config := status.GetDesired()
		state := strings.ToLower(strings.TrimPrefix(status.GetState().String(), "WENDY_COM_NET_"))
		if status.GetState() == litepb.WendyComNetState_WENDY_COM_NET_RUNNING && status.GetActiveLinks() == 0 {
			state = "Waiting for peers"
		}
		mesh := &pb.LocalMeshStatus{
			Configured: &pb.LocalMeshConfiguration{Participate: config.Enabled, Ble: config.Ble, InfrastructureWifi: config.InfrastructureWifi, Nan: config.Nan},
			State:      state, RuntimeAvailable: status.GetState() == litepb.WendyComNetState_WENDY_COM_NET_RUNNING,
			AuthenticatedPeers: status.GetActiveLinks(),
		}
		if status.GetErrorCode() != 0 {
			mesh.Detail = fmt.Sprintf("Device reported mesh error %d.", status.GetErrorCode())
		}
		return NetworkSettings{Mesh: mesh}, nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return NetworkSettings{}, err
	}
	return readNetworkSettings(ctx, conn.Conn), nil
}

func readNetworkSettings(ctx context.Context, conn grpc.ClientConnInterface) NetworkSettings {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	wifi := pb.NewWendyWiFiServiceClient(conn)
	mesh := pb.NewWendyLocalMeshAdminServiceClient(conn)
	var result NetworkSettings
	var wg sync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		value, err := wifi.GetWiFiStatus(ctx, &pb.GetWiFiStatusRequest{})
		if err != nil {
			result.WiFiError = err.Error()
		} else {
			result.WiFi = value
			result.WiFiError = value.GetErrorMessage()
		}
	}()
	go func() {
		defer wg.Done()
		value, err := wifi.ListWiFiNetworks(ctx, &pb.ListWiFiNetworksRequest{})
		if err != nil {
			result.ScanError = err.Error()
		} else {
			result.Networks = value.GetNetworks()
		}
	}()
	go func() {
		defer wg.Done()
		value, err := wifi.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
		if err != nil {
			result.KnownError = err.Error()
		} else {
			result.Known = value.GetNetworks()
		}
	}()
	go func() {
		defer wg.Done()
		value, err := mesh.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
		if err != nil {
			result.MeshError = err.Error()
		} else {
			result.Mesh = value
		}
	}()
	go func() {
		defer wg.Done()
		value, err := mesh.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
		if err != nil {
			result.TopologyError = err.Error()
		} else {
			result.Topology = value
		}
	}()
	wg.Wait()
	return result
}

func (b *Backend) JoinWiFi(session uint64, ssid, password string, security int32, hidden bool) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return err
	}
	if b.lite != nil {
		return b.joinLiteWiFi(ssid, password)
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	_, err = joinAgentWiFi(ctx, conn.Conn, ssid, password, security, hidden)
	return err
}

// WiFiJoinOutcome says how far a join got. Only a request the device never
// answered leaves its Wi-Fi in doubt.
type WiFiJoinOutcome int32

const (
	// WiFiJoinUnconfirmed is a request with no reply: the device may have
	// joined. It is the zero value, so an outcome nobody set stays in doubt.
	WiFiJoinUnconfirmed WiFiJoinOutcome = iota
	// WiFiJoinNotSent is a request that never left the app.
	WiFiJoinNotSent
	// WiFiJoinRejected is the device replying that it did not join.
	WiFiJoinRejected
	// WiFiJoinAccepted is the device replying that it joined.
	WiFiJoinAccepted
)

func joinAgentWiFi(ctx context.Context, conn grpc.ClientConnInterface, ssid, password string, security int32, hidden bool) (WiFiJoinOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if strings.TrimSpace(ssid) == "" || len([]byte(ssid)) > 32 || strings.ContainsRune(ssid, 0) {
		return WiFiJoinNotSent, errors.New("enter a Wi-Fi network name of 1–32 bytes")
	}
	if security < 0 || security > 6 {
		return WiFiJoinNotSent, errors.New("unsupported Wi-Fi security")
	}
	if security == 6 {
		return WiFiJoinNotSent, errors.New("enterprise Wi-Fi credentials are not supported by this connection form")
	}
	if err := validateWiFiPassword(password, security); err != nil {
		return WiFiJoinNotSent, err
	}
	req := &pb.ConnectToWiFiRequest{Ssid: ssid, Password: password, Hidden: &hidden}
	if security != 0 {
		value := pb.WiFiSecurityType(security)
		req.Security = &value
	}
	wifi := pb.NewWendyWiFiServiceClient(conn)
	if password == "" && security > 1 {
		known, err := wifi.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
		if err != nil {
			return WiFiJoinNotSent, err
		}
		found := false
		for _, network := range known.GetNetworks() {
			if network.GetSsid() == ssid {
				found = true
				break
			}
		}
		if !found {
			return WiFiJoinNotSent, errors.New("enter the password for this Wi-Fi network")
		}
		// Security hints update saved profiles. Omit them to reuse stored credentials.
		req.Security, req.Hidden = nil, nil
	}
	value, err := wifi.ConnectToWiFi(ctx, req)
	if err != nil {
		return WiFiJoinUnconfirmed, err
	}
	if err := wifiActionResult(value.GetSuccess(), value.GetErrorMessage()); err != nil {
		return WiFiJoinRejected, err
	}
	return WiFiJoinAccepted, nil
}
func (b *Backend) DisconnectWiFi(session uint64) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	value, err := pb.NewWendyWiFiServiceClient(conn.Conn).DisconnectWiFi(ctx, &pb.DisconnectWiFiRequest{})
	if err != nil {
		return err
	}
	return wifiActionResult(value.GetSuccess(), value.GetErrorMessage())
}
func (b *Backend) ForgetWiFi(session uint64, ssid string) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if strings.TrimSpace(ssid) == "" {
		return errors.New("choose a saved Wi-Fi network")
	}
	value, err := pb.NewWendyWiFiServiceClient(conn.Conn).ForgetWiFiNetwork(ctx, &pb.ForgetWiFiNetworkRequest{Ssid: ssid})
	if err != nil {
		return err
	}
	return wifiActionResult(value.GetSuccess(), value.GetErrorMessage())
}

// Uses the existing authenticated session, including Cloud tunnels. Never use
// Bluetooth onboarding for post-enrollment network management.
func (b *Backend) SetWiFiPriority(session uint64, ssid string, priority int32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ssid) == "" || len([]byte(ssid)) > 32 || strings.ContainsRune(ssid, 0) {
		return errors.New("choose a saved Wi-Fi network")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := pb.NewWendyWiFiServiceClient(conn.Conn)
	response, err := client.SetWiFiNetworkPriority(ctx, &pb.SetWiFiNetworkPriorityRequest{Ssid: ssid, Priority: priority})
	if err != nil {
		return err
	}
	if err := wifiActionResult(response.GetSuccess(), response.GetErrorMessage()); err != nil {
		return err
	}
	saved, err := client.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
	if err != nil {
		return fmt.Errorf("priority was sent but could not be verified; refresh before trying again: %w", err)
	}
	for _, network := range saved.GetNetworks() {
		if network.GetSsid() == ssid && network.GetPriority() == priority {
			return nil
		}
	}
	return errors.New("the device has not confirmed the requested priority; refresh before trying again")
}

func validateWiFiPassword(password string, security int32) error {
	if strings.ContainsRune(password, 0) {
		return errors.New("Wi-Fi passwords cannot contain a null character")
	}
	// Blank is validated against saved profiles separately; never overwrite them.
	if password == "" || security == 0 {
		return nil
	}
	n := len([]byte(password))
	hex := true
	for _, c := range password {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			hex = false
		}
	}
	switch security {
	case 1:
		return errors.New("open networks do not use a password")
	case 2:
		if n != 5 && n != 13 && !((n == 10 || n == 26) && hex) {
			return errors.New("enter a valid WEP key")
		}
	case 3, 4:
		if !(n >= 8 && n <= 63 || n == 64 && hex) {
			return errors.New("use an 8–63 byte password or a 64-digit hexadecimal key")
		}
	case 5:
		if n > 63 {
			return errors.New("use a Wi-Fi password of up to 63 bytes")
		}
	}
	return nil
}

func wifiActionResult(success bool, detail string) error {
	if success {
		return nil
	}
	if detail == "" {
		detail = "the device did not complete the Wi-Fi request"
	}
	return errors.New(detail)
}

// Only changed fields are sent so unrelated saved settings are preserved.
func meshSettingsPatch(changed, enabled uint32) (*pb.ConfigureLocalMeshRequest, error) {
	if changed == 0 || changed & ^uint32(127) != 0 || enabled & ^uint32(127) != 0 {
		return nil, fmt.Errorf("invalid mesh settings update")
	}
	req := &pb.ConfigureLocalMeshRequest{}
	fields := []**bool{&req.Participate, &req.Roam, &req.ShareUplink, &req.Nan, &req.Ble, &req.Ethernet, &req.InfrastructureWifi}
	for i, field := range fields {
		if changed&(1<<i) != 0 {
			value := enabled&(1<<i) != 0
			*field = &value
		}
	}
	return req, nil
}
func (b *Backend) ConfigureMesh(session uint64, changed, enabled uint32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return err
	}
	if b.lite != nil {
		if changed != 1 || enabled & ^uint32(1) != 0 {
			return errors.New("only mesh participation can be changed here on Wendy Lite")
		}
		client, ok := b.lite.(liteMeshConnection)
		if !ok {
			return errors.New("mesh settings are unavailable on this connection")
		}
		status, err := client.GetNetStatus(10 * time.Second)
		if err != nil {
			return err
		}
		if status.GetDesired() == nil {
			return errors.New("device returned no saved mesh settings")
		}
		// Read immediately before writing and preserve carriers, limits, and unknown fields.
		config := proto.Clone(status.Desired).(*litepb.WendyComNetConfig)
		config.Enabled = enabled&1 != 0
		updated, err := client.SetNetConfig(config, 20*time.Second)
		if err != nil {
			return err
		}
		if updated.GetDesired() == nil || updated.GetDesired().Enabled != config.Enabled {
			return errors.New("device did not confirm the mesh participation setting")
		}
		return nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	req, err := meshSettingsPatch(changed, enabled)
	if err != nil {
		return err
	}
	_, err = pb.NewWendyLocalMeshAdminServiceClient(conn.Conn).ConfigureLocalMesh(ctx, req)
	return err
}
