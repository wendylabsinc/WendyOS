package commands

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui/wifitable"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// The command must work when only the v1 agent client is available.
type wifiMutationProbe struct {
	pb.WendyAgentServiceClient
	joins  []*pb.ConnectToWiFiRequest
	writes []*pb.SetWiFiNetworkPriorityRequest
	reads  int
	lost   error
	reject bool
	saved  []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork
}

func (p *wifiMutationProbe) ConnectToWiFi(_ context.Context, req *pb.ConnectToWiFiRequest, _ ...grpc.CallOption) (*pb.ConnectToWiFiResponse, error) {
	p.joins = append(p.joins, req)
	if p.lost != nil {
		return nil, p.lost
	}
	if p.reject {
		detail := "network declined"
		return &pb.ConnectToWiFiResponse{ErrorMessage: &detail}, nil
	}
	return &pb.ConnectToWiFiResponse{Success: true}, nil
}

func (p *wifiMutationProbe) SetWiFiNetworkPriority(_ context.Context, req *pb.SetWiFiNetworkPriorityRequest, _ ...grpc.CallOption) (*pb.SetWiFiNetworkPriorityResponse, error) {
	p.writes = append(p.writes, req)
	return &pb.SetWiFiNetworkPriorityResponse{Success: !p.reject}, nil
}

func (p *wifiMutationProbe) ListKnownWiFiNetworks(context.Context, *pb.ListKnownWiFiNetworksRequest, ...grpc.CallOption) (*pb.ListKnownWiFiNetworksResponse, error) {
	p.reads++
	if p.lost != nil {
		return nil, p.lost
	}
	return &pb.ListKnownWiFiNetworksResponse{Networks: p.saved}, nil
}

func TestWifiMutationJoinDoesNotReplay(t *testing.T) {
	lost := errors.New("lost reply")
	for _, tc := range []struct {
		name, ssid, want string
		lost             error
		reject           bool
		writes           int
	}{
		{"byte limit", strings.Repeat("é", 17), "network name", nil, false, 0},
		{"rejected", "network", "failed to connect: network declined", nil, true, 1},
		{"unconfirmed", "network", "wendy device wifi status", lost, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &wifiMutationProbe{lost: tc.lost, reject: tc.reject}
			stubWifiCommandTarget(t, &SelectedDevice{Agent: &grpcclient.AgentConnection{AgentService: probe}}, nil)
			err := executeWifiCommand("connect", "--ssid", tc.ssid, "--password", "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(probe.joins) != tc.writes || tc.lost != nil && !errors.Is(err, tc.lost) {
				t.Fatalf("joins=%d error=%v", len(probe.joins), err)
			}
		})
	}
}

func TestWifiMutationSavedAndHiddenJoins(t *testing.T) {
	probe := &wifiMutationProbe{saved: []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{{Ssid: "saved"}}}
	client := wifiClient{agent: probe}
	security, hidden := pb.WiFiSecurityType_WIFI_SECURITY_TYPE_WPA2_PSK, true
	req := &pb.ConnectToWiFiRequest{Ssid: "saved", Security: &security, Hidden: &hidden}
	if err := client.Connect(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(probe.joins) != 1 || probe.joins[0].GetSecurity() != security || !probe.joins[0].GetHidden() || probe.joins[0].GetPassword() != "" || req.Security == nil || req.Hidden == nil {
		t.Fatal("saved credentials or caller's request changed")
	}
	req.Ssid = "new"
	if err := client.Connect(t.Context(), req); err == nil {
		t.Fatal("accepted missing password for unsaved network")
	}
	req.Password = "bad"
	if err := client.Connect(t.Context(), req); err == nil {
		t.Fatal("accepted short WPA2 password")
	}
	req.Password = "test-password"
	if err := client.Connect(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(probe.joins) != 2 || !probe.joins[1].GetHidden() || probe.joins[1].GetSecurity() != security || probe.reads != 2 {
		t.Fatal("incorrect join count, saved lookup count or hidden-network hints")
	}
}

func TestWifiMutationEnterpriseActivation(t *testing.T) {
	enterprise := pb.WiFiSecurityType_WIFI_SECURITY_TYPE_WPA2_ENTERPRISE
	for _, tc := range []struct {
		name, savedSSID, password string
		savedSecurity             pb.WiFiSecurityType
		activate                  bool
	}{
		{"saved row", "office", "", enterprise, true},
		{"unsaved", "other", "", enterprise, false},
		{"different profile", "office", "", pb.WiFiSecurityType_WIFI_SECURITY_TYPE_WPA2_PSK, false},
		{"new credentials", "office", "test-password", enterprise, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &wifiMutationProbe{saved: []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{{Ssid: tc.savedSSID, Security: tc.savedSecurity}}}
			handler := wifiTUIHandler{ctx: t.Context(), client: &wifiClient{agent: probe}}
			err := handler.Connect("office", tc.password, enterprise, false)().(wifitable.OpResultMsg).Err
			if !tc.activate {
				if err == nil || len(probe.joins) != 0 {
					t.Fatalf("unexpected enterprise provisioning: joins=%d err=%v", len(probe.joins), err)
				}
				return
			}
			if err != nil || probe.reads != 1 || len(probe.joins) != 1 {
				t.Fatalf("reads=%d joins=%d err=%v", probe.reads, len(probe.joins), err)
			}
			req := probe.joins[0]
			if req.GetSsid() != "office" || req.GetSecurity() != enterprise || req.GetPassword() != "" || req.Hidden != nil {
				t.Fatal("saved enterprise row lost its activation hints")
			}
		})
	}
}

func TestWifiMutationPriorityNeedsReadback(t *testing.T) {
	lost := errors.New("lost readback")
	for _, tc := range []struct {
		name, input   string
		priority      int32
		reject        bool
		lost          error
		writes, reads int
		success       bool
	}{
		{"confirmed", "-7", -7, false, nil, 1, 1, true},
		{"changed", "-7", 7, false, nil, 1, 1, false},
		{"rejected", "-7", -7, true, nil, 1, 0, false},
		{"unavailable", "-7", -7, false, lost, 1, 1, false},
		{"overflow", "2147483648", 0, false, nil, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &wifiMutationProbe{reject: tc.reject, lost: tc.lost, saved: []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{{Ssid: "other", Priority: -7}, {Ssid: "saved", Priority: tc.priority}}}
			stubWifiCommandTarget(t, &SelectedDevice{Agent: &grpcclient.AgentConnection{AgentService: probe}}, nil)
			err := executeWifiCommand("rank", "--ssid", "saved", "--priority", tc.input)
			if (err == nil) != tc.success || len(probe.writes) != tc.writes || probe.reads != tc.reads || tc.lost != nil && !errors.Is(err, tc.lost) {
				t.Fatalf("writes=%d reads=%d error=%v", len(probe.writes), probe.reads, err)
			}
			if len(probe.writes) > 0 && (probe.writes[0].Priority != -7 || probe.writes[0].Ssid != "saved") {
				t.Fatal("wrong saved priority request")
			}
		})
	}
}
