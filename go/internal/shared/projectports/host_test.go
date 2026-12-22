package projectports

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type testPorts struct {
	agentpb.WendyContainerServiceClient
	self    bool
	queries []string
}

type appsStream struct {
	grpc.ServerStreamingClient[agentpb.ListContainersResponse]
	apps []*agentpb.AppContainer
}

func (s *appsStream) Recv() (*agentpb.ListContainersResponse, error) {
	if len(s.apps) == 0 {
		return nil, io.EOF
	}
	first := s.apps[0]
	s.apps = s.apps[1:]
	return &agentpb.ListContainersResponse{Container: first}, nil
}

func (f *testPorts) ListContainers(context.Context, *agentpb.ListContainersRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.ListContainersResponse], error) {
	return &appsStream{apps: []*agentpb.AppContainer{
		{AppName: "stopped", RunningState: agentpb.AppRunningState_STOPPED},
		{AppName: "self", RunningState: agentpb.AppRunningState_RUNNING},
		{AppName: "active", RunningState: agentpb.AppRunningState_RUNNING},
	}}, nil
}

func (f *testPorts) GetContainerPorts(_ context.Context, req *agentpb.GetContainerPortsRequest, _ ...grpc.CallOption) (*agentpb.GetContainerPortsResponse, error) {
	f.queries = append(f.queries, req.AppName)
	protocol := "tcp6"
	if req.AppName == "self" && !f.self {
		protocol = "udp"
	}
	return &agentpb.GetContainerPortsResponse{Ports: []*agentpb.PortEntry{{Protocol: protocol, Port: 8080}}}, nil
}

func webApp() *appconfig.AppConfig {
	return &appconfig.AppConfig{AppID: "self", Entitlements: []appconfig.Entitlement{
		{Type: appconfig.EntitlementNetwork, Mode: "host"},
		{Type: appconfig.EntitlementHTTP, Port: 8080},
	}}
}

func TestOperatorConflictUsesAuthenticatedStreamAndSkipsRedeploy(t *testing.T) {
	tenant, _ := meshid.ParseTenant("11111111-1111-4111-8111-111111111111")
	device, _ := meshid.ParseDevice(tenant, "22222222-2222-4222-8222-222222222222")
	probe := &testPorts{}
	dialed := 0
	conn := &grpcclient.AgentConnection{OperatorMeshTarget: device, ContainerService: probe,
		AppDialer: func(ctx context.Context, port uint16) (net.Conn, error) {
			if _, ok := ctx.Deadline(); !ok || port != 8080 {
				t.Fatalf("invalid probe context or port %d", port)
			}
			dialed++
			local, peer := net.Pipe()
			peer.Close()
			return local, nil
		},
	}
	var p Policy
	var clash *Conflict
	err := p.PreflightHostPorts(t.Context(), conn, webApp())
	if !errors.As(err, &clash) || clash.Holder != "active" || clash.Port != 8080 || dialed != 1 {
		t.Fatalf("selected operator stream conflict: %v, probes=%d", err, dialed)
	}
	if len(probe.queries) != 2 || probe.queries[0] != "self" || probe.queries[1] != "active" {
		t.Fatalf("port queries: %v", probe.queries)
	}
	probe.self = true
	if err := p.PreflightHostPorts(t.Context(), conn, webApp()); err != nil || dialed != 1 {
		t.Fatalf("redeploy: %v, probes=%d", err, dialed)
	}
}

func TestLostVMEndpointDoesNotClaimALocalListener(t *testing.T) {
	probe := &testPorts{}
	conn := &grpcclient.AgentConnection{SimulatorName: "expected", Addr: "127.0.0.1:53001", Host: "127.0.0.1", ContainerService: probe}
	notices, forwards := 0, 0
	p := Policy{
		VMStatuses: func() ([]vm.Status, error) {
			return []vm.Status{{Name: "new", Running: true, State: vm.State{NetMode: vm.NetUser, AgentPort: 53001}}}, nil
		},
		Notice: func(holder string, port int) {
			if holder != "active" || port != 8080 {
				t.Fatal("wrong notice")
			}
			notices++
		},
		Forward: func(context.Context, string, []int) error { forwards++; return nil },
	}
	if err := p.PreflightHostPorts(t.Context(), conn, webApp()); err != nil || notices != 1 {
		t.Fatalf("unverified conflict: %v, notices=%d", err, notices)
	}
	if err := p.PrepareVMAppPorts(t.Context(), conn, webApp()); err == nil || forwards != 0 {
		t.Fatalf("forwarded to another VM: %v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.PreflightHostPorts(canceled, conn, webApp()); !errors.Is(err, context.Canceled) || len(probe.queries) != 2 {
		t.Fatalf("checked ports after cancellation: %v", err)
	}
	if err := p.PrepareVMAppPorts(canceled, conn, webApp()); !errors.Is(err, context.Canceled) || forwards != 0 {
		t.Fatalf("forwarded ports after cancellation: %v", err)
	}
}
