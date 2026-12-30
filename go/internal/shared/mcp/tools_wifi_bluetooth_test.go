package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// fakeWiFiBluetoothServer implements the WiFi and Bluetooth methods of
// WendyAgentServiceServer for tests.
type fakeWiFiBluetoothServer struct {
	agentpb.UnimplementedWendyAgentServiceServer
	wifiNetworks      []*agentpb.ListWiFiNetworksResponse_WiFiNetwork
	knownNetworks     []*agentpb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork
	wifiConnectResp   *agentpb.ConnectToWiFiResponse
	wifiStatusResp    *agentpb.GetWiFiStatusResponse
	wifiDisconnectErr error
	btPeripherals     []*agentpb.DiscoveredBluetoothPeripheral
}

func (s *fakeWiFiBluetoothServer) ListWiFiNetworks(_ context.Context, _ *agentpb.ListWiFiNetworksRequest) (*agentpb.ListWiFiNetworksResponse, error) {
	return &agentpb.ListWiFiNetworksResponse{Networks: s.wifiNetworks}, nil
}

func (s *fakeWiFiBluetoothServer) ConnectToWiFi(_ context.Context, _ *agentpb.ConnectToWiFiRequest) (*agentpb.ConnectToWiFiResponse, error) {
	if s.wifiConnectResp != nil {
		return s.wifiConnectResp, nil
	}
	return &agentpb.ConnectToWiFiResponse{Success: true}, nil
}

func (s *fakeWiFiBluetoothServer) GetWiFiStatus(_ context.Context, _ *agentpb.GetWiFiStatusRequest) (*agentpb.GetWiFiStatusResponse, error) {
	if s.wifiStatusResp != nil {
		return s.wifiStatusResp, nil
	}
	return &agentpb.GetWiFiStatusResponse{Connected: false}, nil
}

func (s *fakeWiFiBluetoothServer) DisconnectWiFi(_ context.Context, _ *agentpb.DisconnectWiFiRequest) (*agentpb.DisconnectWiFiResponse, error) {
	return &agentpb.DisconnectWiFiResponse{Success: s.wifiDisconnectErr == nil}, nil
}

func (s *fakeWiFiBluetoothServer) ListKnownWiFiNetworks(_ context.Context, _ *agentpb.ListKnownWiFiNetworksRequest) (*agentpb.ListKnownWiFiNetworksResponse, error) {
	return &agentpb.ListKnownWiFiNetworksResponse{Networks: s.knownNetworks}, nil
}

func (s *fakeWiFiBluetoothServer) ScanBluetoothPeripherals(stream agentpb.WendyAgentService_ScanBluetoothPeripheralsServer) error {
	_, _ = stream.Recv()
	if len(s.btPeripherals) > 0 {
		_ = stream.Send(&agentpb.ScanBluetoothPeripheralsResponse{
			DiscoveredDevices: s.btPeripherals,
		})
	}
	return nil
}

func (s *fakeWiFiBluetoothServer) ConnectBluetoothPeripheral(_ context.Context, _ *agentpb.ConnectBluetoothPeripheralRequest) (*agentpb.ConnectBluetoothPeripheralResponse, error) {
	return &agentpb.ConnectBluetoothPeripheralResponse{}, nil
}

func (s *fakeWiFiBluetoothServer) DisconnectBluetoothPeripheral(_ context.Context, _ *agentpb.DisconnectBluetoothPeripheralRequest) (*agentpb.DisconnectBluetoothPeripheralResponse, error) {
	return &agentpb.DisconnectBluetoothPeripheralResponse{}, nil
}

func startFakeAgentWiFiServer(t *testing.T, fake *fakeWiFiBluetoothServer) *grpcclient.AgentConnection {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	g := grpc.NewServer()
	agentpb.RegisterWendyAgentServiceServer(g, fake)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop() })

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &grpcclient.AgentConnection{
		Conn:         conn,
		AgentService: agentpb.NewWendyAgentServiceClient(conn),
	}
}

func TestWiFiList_NotConnected(t *testing.T) {
	srv := New(&config.Config{}, nil)
	result, err := srv.callTool(context.Background(), "wifi_list", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected IsError=true when not connected")
	}
}

func TestWiFiList_ReturnsNetworks(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		wifiNetworks: []*agentpb.ListWiFiNetworksResponse_WiFiNetwork{
			{Ssid: "MyNetwork", IsConnected: true},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_list", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	networks := listPayload(t, result, "networks")
	if len(networks) != 1 {
		t.Fatalf("expected 1 network, got %d", len(networks))
	}
	if networks[0]["ssid"] != "MyNetwork" {
		t.Errorf("ssid = %v, want MyNetwork", networks[0]["ssid"])
	}
}

func TestWiFiList_HasStructuredContent(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		wifiNetworks: []*agentpb.ListWiFiNetworksResponse_WiFiNetwork{
			{Ssid: "MyNetwork", IsConnected: true},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_list", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if _, ok := structuredMap(t, result)["networks"]; !ok {
		t.Error("wifi_list envelope is missing the networks key")
	}
}

func TestWiFiList_MaxBytesTruncates(t *testing.T) {
	networks := make([]*agentpb.ListWiFiNetworksResponse_WiFiNetwork, 0, 200)
	for i := 0; i < 200; i++ {
		networks = append(networks, &agentpb.ListWiFiNetworksResponse_WiFiNetwork{Ssid: "some-padding-ssid-value"})
	}
	fake := &fakeWiFiBluetoothServer{wifiNetworks: networks}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_list", map[string]any{"max_bytes": 50})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("truncation is not an error result: %v", result.Content)
	}
	sc := structuredMap(t, result)
	if sc["truncated"] != true {
		t.Errorf("expected truncated=true, got %v", sc["truncated"])
	}
}

func TestWiFiConnect_Success(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		wifiConnectResp: &agentpb.ConnectToWiFiResponse{Success: true},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_connect", map[string]any{
		"ssid":     "MyNetwork",
		"password": "secret",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	text := result.Content[0].(mcpgo.TextContent).Text
	if text != "connected to MyNetwork" {
		t.Errorf("text = %q, want %q", text, "connected to MyNetwork")
	}
}

func TestWiFiStatus_ReturnsJSON(t *testing.T) {
	ssid := "Home"
	fake := &fakeWiFiBluetoothServer{
		wifiStatusResp: &agentpb.GetWiFiStatusResponse{
			Connected: true,
			Ssid:      &ssid,
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_status", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	text := result.Content[0].(mcpgo.TextContent).Text
	var status map[string]any
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		t.Fatalf("invalid JSON: %v\ntext: %s", err, text)
	}
	if status["ssid"] != "Home" {
		t.Errorf("ssid = %v, want Home", status["ssid"])
	}
	if status["connected"] != true {
		t.Errorf("connected = %v, want true", status["connected"])
	}
}

func TestWiFiDisconnect_Success(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_disconnect", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	text := result.Content[0].(mcpgo.TextContent).Text
	var outcome grpcclient.WiFiDisconnectResult
	if err := json.Unmarshal([]byte(text), &outcome); err != nil {
		t.Fatalf("invalid disconnect outcome: %s: %v", text, err)
	}
	if outcome.State != "completed" || !outcome.CompletionConfirmed || outcome.Success == nil || !*outcome.Success || !outcome.Legacy || outcome.Warning == "" {
		t.Fatalf("legacy completed disconnect = %+v", outcome)
	}
}

func TestWiFiKnownNetworks_ReturnsNetworks(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		knownNetworks: []*agentpb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{
			{Ssid: "HomeNet", Priority: 1},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "wifi_known_networks", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	networks := listPayload(t, result, "networks")
	if len(networks) != 1 || networks[0]["ssid"] != "HomeNet" {
		t.Errorf("unexpected networks: %v", networks)
	}
}

func TestBluetoothScan_NotConnected(t *testing.T) {
	srv := New(&config.Config{}, nil)
	result, err := srv.callTool(context.Background(), "bluetooth_scan", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected IsError=true when not connected")
	}
}

func TestBluetoothScan_ReturnsPeripherals(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		btPeripherals: []*agentpb.DiscoveredBluetoothPeripheral{
			{Name: "HeadPhones", Address: "AA:BB:CC:DD:EE:FF", Rssi: -60},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_scan", map[string]any{"timeout_seconds": 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	devices := listPayload(t, result, "devices")
	if len(devices) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devices))
	}
	if devices[0]["name"] != "HeadPhones" {
		t.Errorf("name = %v, want HeadPhones", devices[0]["name"])
	}
}

func TestBluetoothScan_ReportsLinkTimeouts(t *testing.T) {
	eff, req := uint32(500), uint32(3000)
	fake := &fakeWiFiBluetoothServer{
		btPeripherals: []*agentpb.DiscoveredBluetoothPeripheral{
			{Name: "Xbox Wireless Controller", Address: "AA:BB:CC:DD:EE:FF", Connected: true,
				SupervisionTimeoutMs: &eff, RequestedSupervisionTimeoutMs: &req},
			{Name: "HeadPhones", Address: "11:22:33:44:55:66"},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_scan", map[string]any{"timeout_seconds": 2})
	if err != nil || result.IsError {
		t.Fatalf("bluetooth_scan = %v, %v", result, err)
	}
	byAddr := map[string]map[string]any{}
	for _, d := range listPayload(t, result, "devices") {
		byAddr[d["address"].(string)] = d
	}
	pad := byAddr["AA:BB:CC:DD:EE:FF"]
	if pad["supervision_timeout_ms"] != float64(500) || pad["requested_supervision_timeout_ms"] != float64(3000) {
		t.Errorf("pad link timeouts = %v/%v; want 500/3000", pad["supervision_timeout_ms"], pad["requested_supervision_timeout_ms"])
	}
	if _, ok := byAddr["11:22:33:44:55:66"]["supervision_timeout_ms"]; ok {
		t.Error("a peripheral with no reported timeout must not carry the key")
	}
}

func TestBluetoothScan_HasStructuredContent(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{
		btPeripherals: []*agentpb.DiscoveredBluetoothPeripheral{
			{Name: "HeadPhones", Address: "AA:BB:CC:DD:EE:FF", Rssi: -60},
		},
	}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_scan", map[string]any{"timeout_seconds": 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if _, ok := structuredMap(t, result)["devices"]; !ok {
		t.Error("bluetooth_scan envelope is missing the devices key")
	}
}

func TestBluetoothScan_MaxBytesTruncates(t *testing.T) {
	peripherals := make([]*agentpb.DiscoveredBluetoothPeripheral, 0, 200)
	for i := 0; i < 200; i++ {
		peripherals = append(peripherals, &agentpb.DiscoveredBluetoothPeripheral{
			Name:    "some-padding-peripheral-name",
			Address: fmt.Sprintf("AA:BB:CC:DD:EE:%02X", i%256),
		})
	}
	fake := &fakeWiFiBluetoothServer{btPeripherals: peripherals}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_scan", map[string]any{"timeout_seconds": 2, "max_bytes": 50})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("truncation is not an error result: %v", result.Content)
	}
	sc := structuredMap(t, result)
	if sc["truncated"] != true {
		t.Errorf("expected truncated=true, got %v", sc["truncated"])
	}
}

func TestBluetoothConnect_Success(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_connect", map[string]any{"address": "AA:BB:CC:DD:EE:FF"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	text := result.Content[0].(mcpgo.TextContent).Text
	if text != "connected to AA:BB:CC:DD:EE:FF" {
		t.Errorf("text = %q", text)
	}
}

func TestBluetoothDisconnect_Success(t *testing.T) {
	fake := &fakeWiFiBluetoothServer{}
	conn := startFakeAgentWiFiServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "bluetooth_disconnect", map[string]any{"address": "AA:BB:CC:DD:EE:FF"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	text := result.Content[0].(mcpgo.TextContent).Text
	if text != "disconnected from AA:BB:CC:DD:EE:FF" {
		t.Errorf("text = %q", text)
	}
}
