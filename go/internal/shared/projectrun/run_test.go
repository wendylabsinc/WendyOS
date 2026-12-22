package projectrun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fixtureAgent struct {
	pb.WendyContainerServiceClient
	created *pb.CreateContainerRequest
	started context.Context
	closed  int
}

func (a *fixtureAgent) Close() error { a.closed++; return nil }
func (a *fixtureAgent) ValidateContainer(context.Context, *pb.CreateContainerRequest, ...grpc.CallOption) (*pb.ValidateContainerResponse, error) {
	return &pb.ValidateContainerResponse{}, nil
}
func (a *fixtureAgent) CreateContainer(_ context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.CreateContainerResponse, error) {
	a.created = r
	return &pb.CreateContainerResponse{}, nil
}
func (a *fixtureAgent) StartContainer(ctx context.Context, _ *pb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	a.started = ctx
	return &ack{}, nil
}

type ack struct {
	grpc.ServerStreamingClient[pb.RunContainerLayersResponse]
}

func (*ack) Recv() (*pb.RunContainerLayersResponse, error) {
	return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
}

func TestRunBorrowsAgent(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	for name, contents := range map[string]string{"compose.yaml": "services:\n  worker:\n    image: example/worker:1\n", "wendy.json": "{\"appId\":\"robot\"}"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	for _, start := range []bool{false, true} {
		a := &fixtureAgent{}
		conn := &grpcclient.AgentConnection{Host: "unix:agent", ContainerService: a, ExtraClosers: []io.Closer{a}}
		conn.CacheAgentVersion(&pb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "arm64"})
		var progress bytes.Buffer
		result, err := (Runner{}).Run(ctx, conn, deploy.Request{ProjectPath: dir, BuildType: "compose", Start: start, Progress: &progress})
		if err != nil {
			t.Fatal(err)
		}
		expected := "created"
		if start {
			expected = "started"
		}
		if result == nil || result.App != "robot" || result.Status != expected || result.Readiness != "not_checked" || a.created == nil || (a.started != nil) != start {
			t.Fatalf("receipt %+v created %v started %v", result, a.created, a.started)
		}
		if start && (a.started.Err() != context.Canceled || progress.Len() == 0) {
			t.Fatalf("stream %v progress %q", a.started.Err(), progress.String())
		}
		if a.closed != 0 || ctx.Err() != nil {
			t.Fatal("deployment released caller resources")
		}
		conn.Close()
		if a.closed != 1 {
			t.Fatal("caller cannot close connection")
		}
	}
}

func TestRunRejectsInvalidInputBeforeDeployment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Runner{}).Run(ctx, nil, deploy.Request{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, req := range []deploy.Request{{}, {ProjectPath: "sample", WaitReady: true}, {ProjectPath: "sample", Start: true, ReadinessTimeout: time.Minute}, {ProjectPath: "sample", Start: true, WaitReady: true, ReadinessTimeout: time.Millisecond}} {
		if _, err := begin(t.Context(), &grpcclient.AgentConnection{Host: "unix:agent"}, req); err == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
}

func TestRegistryRetryRequiresUnambiguousFailure(t *testing.T) {
	refused := status.Error(codes.Unimplemented, "no layer support")
	lost := status.Error(codes.Unavailable, "lost response")
	if !canRetryRegistry(refused, true, true, true) || !canRetryRegistry(lost, false, false, true) {
		t.Fatal("safe fallback refused")
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, imagebuild.ErrBuildFailed, lost} {
		if canRetryRegistry(err, false, true, true) || canRetryRegistry(err, true, false, true) {
			t.Fatalf("unsafe fallback on %v", err)
		}
	}
}
