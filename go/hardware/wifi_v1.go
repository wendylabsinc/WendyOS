package hardware

import (
	"context"

	v1 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

// JoinWiFiV1 applies JoinWiFi's validation and outcome rules to an existing
// agent service client. Omitted security and hidden hints remain absent so
// the agent can select security from its own scan. The request is not changed.
func JoinWiFiV1(ctx context.Context, client v1.WendyAgentServiceClient, request *v1.ConnectToWiFiRequest) (WiFiJoinOutcome, error) {
	req := &pb.ConnectToWiFiRequest{Ssid: request.GetSsid(), Password: request.GetPassword()}
	if request != nil {
		req.Hidden = request.Hidden
		if request.Security != nil {
			security := pb.WiFiSecurityType(request.GetSecurity())
			req.Security = &security
		}
	}
	return joinWiFi(ctx, wifiV1{client}, req, true)
}

// SetWiFiPriorityV1 verifies a single priority change using the same agent
// service client that accepted the write. It never redials or replays a write.
func SetWiFiPriorityV1(ctx context.Context, client v1.WendyAgentServiceClient, ssid string, priority int32) error {
	return setWiFiPriority(ctx, wifiV1{client}, ssid, priority)
}

// wifiV1 translates only fields used by the shared mutation workflow.
type wifiV1 struct{ client v1.WendyAgentServiceClient }

func (v wifiV1) ConnectToWiFi(ctx context.Context, req *pb.ConnectToWiFiRequest, opts ...grpc.CallOption) (*pb.ConnectToWiFiResponse, error) {
	in := &v1.ConnectToWiFiRequest{Ssid: req.Ssid, Password: req.Password, Hidden: req.Hidden}
	if req.Security != nil {
		security := v1.WiFiSecurityType(req.GetSecurity())
		in.Security = &security
	}
	result, err := v.client.ConnectToWiFi(ctx, in, opts...)
	if err != nil || result == nil {
		return nil, err
	}
	return &pb.ConnectToWiFiResponse{Success: result.Success, ErrorMessage: result.ErrorMessage}, nil
}

func (v wifiV1) ListKnownWiFiNetworks(ctx context.Context, _ *pb.ListKnownWiFiNetworksRequest, opts ...grpc.CallOption) (*pb.ListKnownWiFiNetworksResponse, error) {
	result, err := v.client.ListKnownWiFiNetworks(ctx, &v1.ListKnownWiFiNetworksRequest{}, opts...)
	if err != nil {
		return nil, err
	}
	out := &pb.ListKnownWiFiNetworksResponse{}
	for _, n := range result.GetNetworks() {
		out.Networks = append(out.Networks, &pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{Ssid: n.GetSsid(), Priority: n.GetPriority(), Security: pb.WiFiSecurityType(n.GetSecurity())})
	}
	return out, nil
}

func (v wifiV1) SetWiFiNetworkPriority(ctx context.Context, req *pb.SetWiFiNetworkPriorityRequest, opts ...grpc.CallOption) (*pb.SetWiFiNetworkPriorityResponse, error) {
	result, err := v.client.SetWiFiNetworkPriority(ctx, &v1.SetWiFiNetworkPriorityRequest{Ssid: req.Ssid, Priority: req.Priority}, opts...)
	if err != nil || result == nil {
		return nil, err
	}
	return &pb.SetWiFiNetworkPriorityResponse{Success: result.Success, ErrorMessage: result.ErrorMessage}, nil
}
