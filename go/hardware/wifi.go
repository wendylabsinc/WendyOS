package hardware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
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

// ReadNetworkSettings reads Wi-Fi and mesh concurrently and reports partial
// failures per section. The supplied agent connection remains caller-owned.
func ReadNetworkSettings(ctx context.Context, conn grpc.ClientConnInterface) NetworkSettings {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	mesh := pb.NewWendyLocalMeshAdminServiceClient(conn)
	var result NetworkSettings
	var wg sync.WaitGroup
	wg.Add(2)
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

	wifi, err := ReadWiFi(ctx, conn, true)
	if err != nil {
		wifi.WiFiError = err.Error()
	}
	wg.Wait()
	wifi.Mesh, wifi.MeshError = result.Mesh, result.MeshError
	wifi.Topology, wifi.TopologyError = result.Topology, result.TopologyError
	return wifi
}

// ReadWiFi returns current status and optionally visible and known networks.
// Only failure to obtain status is fatal.
func ReadWiFi(ctx context.Context, conn grpc.ClientConnInterface, scan bool) (NetworkSettings, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := pb.NewWendyWiFiServiceClient(conn)
	var result NetworkSettings
	var statusErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		result.WiFi, statusErr = client.GetWiFiStatus(ctx, &pb.GetWiFiStatusRequest{})
		if statusErr == nil {
			result.WiFiError = result.WiFi.GetErrorMessage()
		}
	}()
	if scan {
		wg.Add(2)
		go func() {
			defer wg.Done()
			response, err := client.ListWiFiNetworks(ctx, &pb.ListWiFiNetworksRequest{})
			if err != nil {
				result.ScanError = err.Error()
			} else {
				result.Networks = response.GetNetworks()
			}
		}()
		go func() {
			defer wg.Done()
			response, err := client.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
			if err != nil {
				result.KnownError = err.Error()
			} else {
				result.Known = response.GetNetworks()
			}
		}()
	}
	wg.Wait()
	return result, statusErr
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

// The agent's two service versions use the same network manager. Select the
// wire protocol up front so a lost reply never causes another mutation.
type wifiMutationClient interface {
	ConnectToWiFi(context.Context, *pb.ConnectToWiFiRequest, ...grpc.CallOption) (*pb.ConnectToWiFiResponse, error)
	ListKnownWiFiNetworks(context.Context, *pb.ListKnownWiFiNetworksRequest, ...grpc.CallOption) (*pb.ListKnownWiFiNetworksResponse, error)
	SetWiFiNetworkPriority(context.Context, *pb.SetWiFiNetworkPriorityRequest, ...grpc.CallOption) (*pb.SetWiFiNetworkPriorityResponse, error)
}

// JoinWiFi submits a single join. A lost response is not a rejection.
// Reconnect and inspect status before considering another attempt.
func JoinWiFi(ctx context.Context, conn grpc.ClientConnInterface, ssid, password string, security pb.WiFiSecurityType, hidden bool) (WiFiJoinOutcome, error) {
	req := &pb.ConnectToWiFiRequest{Ssid: ssid, Password: password, Hidden: &hidden}
	if security != 0 {
		req.Security = &security
	}
	return joinWiFi(ctx, pb.NewWendyWiFiServiceClient(conn), req, false)
}

// req is owned by this operation so saved-profile hints can be cleared
// without changing the caller's request.
func joinWiFi(ctx context.Context, wifi wifiMutationClient, req *pb.ConnectToWiFiRequest, preserveProfileHints bool) (WiFiJoinOutcome, error) {
	ssid, password, security := req.GetSsid(), req.GetPassword(), req.GetSecurity()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if strings.TrimSpace(ssid) == "" || len([]byte(ssid)) > 32 || strings.ContainsRune(ssid, 0) {
		return WiFiJoinNotSent, errors.New("enter a Wi-Fi network name of 1–32 bytes")
	}
	if security < 0 || security > 6 {
		return WiFiJoinNotSent, errors.New("unsupported Wi-Fi security")
	}
	enterprise := security == pb.WiFiSecurityType_WIFI_SECURITY_TYPE_WPA2_ENTERPRISE
	if enterprise && (password != "" || !preserveProfileHints) {
		return WiFiJoinNotSent, errors.New("enterprise Wi-Fi credentials are not supported by this connection form")
	}
	if err := validateWiFiPassword(password, security); err != nil {
		return WiFiJoinNotSent, err
	}
	if password == "" && security > 1 {
		known, err := wifi.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
		if err != nil {
			return WiFiJoinNotSent, err
		}
		found := false
		for _, network := range known.GetNetworks() {
			if network.GetSsid() == ssid {
				found = !enterprise || network.GetSecurity() == security
				break
			}
		}
		if !found {
			if enterprise {
				return WiFiJoinNotSent, errors.New("a saved enterprise Wi-Fi profile is required")
			}
			return WiFiJoinNotSent, errors.New("enter the password for this Wi-Fi network")
		}
		// The v1 table uses these fields to activate a profile by UUID even
		// when absent from the scan. A blank password leaves its key intact.
		if !preserveProfileHints {
			req.Security, req.Hidden = nil, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return WiFiJoinNotSent, err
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

func DisconnectWiFi(ctx context.Context, conn grpc.ClientConnInterface) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	value, err := pb.NewWendyWiFiServiceClient(conn).DisconnectWiFi(ctx, &pb.DisconnectWiFiRequest{})
	if err != nil {
		return err
	}
	return wifiActionResult(value.GetSuccess(), value.GetErrorMessage())
}

func ForgetWiFi(ctx context.Context, conn grpc.ClientConnInterface, ssid string) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if strings.TrimSpace(ssid) == "" {
		return errors.New("choose a saved Wi-Fi network")
	}
	value, err := pb.NewWendyWiFiServiceClient(conn).ForgetWiFiNetwork(ctx, &pb.ForgetWiFiNetworkRequest{Ssid: ssid})
	if err != nil {
		return err
	}
	return wifiActionResult(value.GetSuccess(), value.GetErrorMessage())
}

// SetWiFiPriority updates a saved network and verifies the priority by
// reading the saved profiles back. A failed read does not retry the write.
func SetWiFiPriority(ctx context.Context, conn grpc.ClientConnInterface, ssid string, priority int32) error {
	return setWiFiPriority(ctx, pb.NewWendyWiFiServiceClient(conn), ssid, priority)
}

func setWiFiPriority(ctx context.Context, client wifiMutationClient, ssid string, priority int32) error {
	if strings.TrimSpace(ssid) == "" || len([]byte(ssid)) > 32 || strings.ContainsRune(ssid, 0) {
		return errors.New("choose a saved Wi-Fi network")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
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

func validateWiFiPassword(password string, security pb.WiFiSecurityType) error {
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
