package main

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// These isolated public-contract RPC controls exercise the retained Go paging
// transport. Authentication and the live Cloud service are deliberately absent.
func TestSelectionPublicContract(t *testing.T) {
	for _, scenario := range []string{"empty", "pages", "empty-before-total", "later-empty", "stream-failure", "device-failure", "repeated-token"} {
		t.Run(scenario, func(t *testing.T) {
			server := &selectionContractServer{scenario: scenario}
			conn := selectionConnection(t, server)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			value, err := selectionFixture(ctx, conn, nil, options{operation: "selection-state-raw", tenant: "control-organization", app: "sh.wendy.e2e.selection-control"})
			failed := scenario == "stream-failure" || scenario == "device-failure" || scenario == "repeated-token"
			if (err != nil) != failed {
				t.Fatalf("failed=%v, expected=%v", err != nil, failed)
			}
			if failed {
				if value != nil {
					t.Fatal("failed read returned partial evidence")
				}
				if scenario != "repeated-token" && status.Code(err) != codes.Unavailable {
					t.Fatal("read failure lost its status")
				}
				if scenario == "repeated-token" && err.Error() != "repeated page token" {
					t.Fatal("missing repeated-token refusal")
				}
				return
			}
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var evidence struct {
				OrganizationID  string                    `json:"organizationId"`
				AppID           string                    `json:"appId"`
				DeploymentPages []selectionDeploymentPage `json:"deploymentPages"`
				DevicePages     []selectionDevicePage     `json:"devicePages"`
			}
			if err := json.Unmarshal(data, &evidence); err != nil {
				t.Fatal(err)
			}
			if evidence.OrganizationID != "control-organization" || evidence.AppID != "sh.wendy.e2e.selection-control" || len(evidence.DeploymentPages) == 0 || len(evidence.DevicePages) == 0 {
				t.Fatal("missing scoped raw evidence")
			}
			for _, page := range evidence.DeploymentPages {
				if page.Limit != 2 || !page.IncludeRemoved {
					t.Fatal("request metadata changed")
				}
				for _, frame := range page.Frames {
					for _, row := range frame.Deployments {
						if row.ID == "" || row.AppID != evidence.AppID || row.OrganizationID != evidence.OrganizationID {
							t.Fatal("row projection lost scope")
						}
					}
				}
			}
			server.mu.Lock()
			offsets := append([]int32{}, server.offsets...)
			tokens := append([]string{}, server.tokens...)
			server.mu.Unlock()
			if len(offsets) == 0 || offsets[0] != 0 {
				t.Fatal("initial offset was not read")
			}
			switch scenario {
			case "pages":
				if len(offsets) != 2 || offsets[1] != 2 || len(tokens) != 3 || tokens[1] != "second" || tokens[2] != "third" {
					t.Fatalf("missing continuation: offsets=%v, tokens=%v", offsets, tokens)
				}
				if len(evidence.DeploymentPages) != 2 || len(evidence.DeploymentPages[0].Frames) != 2 || len(evidence.DeploymentPages[1].Frames) != 1 || evidence.DeploymentPages[1].Frames[0].Deployments[0].ID != "third" {
					t.Fatal("stream frame/page was dropped")
				}
				if len(evidence.DevicePages) != 3 || len(evidence.DevicePages[0].Rows) != 0 || evidence.DevicePages[1].Rows[0].AssetID != "asset-A" || evidence.DevicePages[2].Rows[0].AssetID != "asset-B" || evidence.DevicePages[2].NextPageToken != "" {
					t.Fatal("device page projection was dropped")
				}
			case "empty-before-total":
				frame := evidence.DeploymentPages[0].Frames[0]
				if frame.Total != 1 || len(frame.Deployments) != 0 {
					t.Fatal("premature empty-page evidence lost")
				}
			case "later-empty":
				if len(evidence.DeploymentPages) != 2 || evidence.DeploymentPages[1].Offset != 2 {
					t.Fatal("later empty page was dropped")
				}
				frame := evidence.DeploymentPages[1].Frames[0]
				if frame.Total != 3 || len(frame.Deployments) != 0 {
					t.Fatal("earlier advertised total lost")
				}
			}
		})
	}
}

type selectionContractServer struct {
	pb.UnimplementedDeploymentServiceServer
	scenario string
	mu       sync.Mutex
	offsets  []int32
	tokens   []string
}

func (s *selectionContractServer) ListDeployments(r *pb.ListDeploymentsRequest, stream grpc.ServerStreamingServer[pb.ListDeploymentsResponse]) error {
	if r.OrganizationId != "control-organization" || r.AppId != "sh.wendy.e2e.selection-control" || r.Limit != 2 || !r.IncludeRemoved {
		return status.Error(codes.InvalidArgument, "wrong scoped read")
	}
	s.mu.Lock()
	s.offsets = append(s.offsets, r.Offset)
	s.mu.Unlock()
	row := func(id string) *pb.Deployment {
		return &pb.Deployment{Id: id, OrganizationId: r.OrganizationId, AppId: r.AppId}
	}
	if s.scenario == "empty-before-total" {
		return stream.Send(&pb.ListDeploymentsResponse{Total: 1})
	}
	if s.scenario != "pages" && s.scenario != "later-empty" && s.scenario != "stream-failure" {
		return stream.Send(&pb.ListDeploymentsResponse{})
	}
	if r.Offset == 0 {
		for _, id := range []string{"first", "second"} {
			if err := stream.Send(&pb.ListDeploymentsResponse{Total: 3, Deployments: []*pb.Deployment{row(id)}}); err != nil {
				return err
			}
			if s.scenario == "stream-failure" {
				return status.Error(codes.Unavailable, "ordinary interrupted read")
			}
		}
		return nil
	}
	if r.Offset != 2 {
		return status.Error(codes.InvalidArgument, "wrong continuation offset")
	}
	if s.scenario == "later-empty" {
		return stream.Send(&pb.ListDeploymentsResponse{Total: 3})
	}
	return stream.Send(&pb.ListDeploymentsResponse{Total: 3, Deployments: []*pb.Deployment{row("third")}})
}

func (s *selectionContractServer) ListAppDeviceStates(_ context.Context, r *pb.ListAppDeviceStatesRequest) (*pb.ListAppDeviceStatesResponse, error) {
	if r.OrganizationId != "control-organization" || r.AppId != "sh.wendy.e2e.selection-control" || r.PageSize != 2 {
		return nil, status.Error(codes.InvalidArgument, "wrong scoped read")
	}
	s.mu.Lock()
	s.tokens = append(s.tokens, r.PageToken)
	s.mu.Unlock()
	if s.scenario == "device-failure" {
		return nil, status.Error(codes.Unavailable, "ordinary unavailable read")
	}
	if s.scenario == "repeated-token" {
		return &pb.ListAppDeviceStatesResponse{NextPageToken: "second"}, nil
	}
	if s.scenario != "pages" {
		return &pb.ListAppDeviceStatesResponse{}, nil
	}
	switch r.PageToken {
	case "":
		return &pb.ListAppDeviceStatesResponse{NextPageToken: "second"}, nil
	case "second":
		return &pb.ListAppDeviceStatesResponse{Rows: []*pb.AppDeviceState{{AssetId: "asset-A", State: &pb.AssetApp{AppId: r.AppId}}}, NextPageToken: "third"}, nil
	case "third":
		return &pb.ListAppDeviceStatesResponse{Rows: []*pb.AppDeviceState{{AssetId: "asset-B", State: &pb.AssetApp{AppId: r.AppId}}}}, nil
	default:
		return nil, status.Error(codes.InvalidArgument, "wrong continuation token")
	}
}

func selectionConnection(t *testing.T, handler pb.DeploymentServiceServer) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1_048_576)
	server := grpc.NewServer()
	pb.RegisterDeploymentServiceServer(server, handler)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:///selection-control", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		server.Stop()
		_ = listener.Close()
		<-done
	})
	return conn
}
