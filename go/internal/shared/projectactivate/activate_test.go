package projectactivate

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type containers struct {
	pb.WendyContainerServiceClient
	created *pb.CreateContainerRequest
	started *pb.StartContainerRequest
	state   *pb.AppContainer
	layers  []string
	listCtx context.Context
	start   *output
	noAck   bool
}

func (c *containers) CreateContainer(_ context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.CreateContainerResponse, error) {
	c.created = r
	return &pb.CreateContainerResponse{}, nil
}

func (c *containers) StartContainer(ctx context.Context, r *pb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	c.started = r
	c.start = &output{ctx: ctx, noAck: c.noAck, done: make(chan struct{})}
	return c.start, nil
}

func (c *containers) QueryLayers(context.Context, *pb.QueryLayersRequest, ...grpc.CallOption) (*pb.QueryLayersResponse, error) {
	r := &pb.QueryLayersResponse{}
	for _, id := range c.layers {
		r.Present = append(r.Present, &pb.PresentLayer{DiffId: id})
	}
	return r, nil
}

func (c *containers) ListContainers(ctx context.Context, _ *pb.ListContainersRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.ListContainersResponse], error) {
	c.listCtx = ctx
	return &list{state: c.state}, nil
}

type list struct {
	grpc.ServerStreamingClient[pb.ListContainersResponse]
	state *pb.AppContainer
}

func (s *list) Recv() (*pb.ListContainersResponse, error) {
	if s.state == nil {
		return nil, io.EOF
	}
	state := s.state
	s.state = nil
	return &pb.ListContainersResponse{Container: state}, nil
}

type output struct {
	grpc.ServerStreamingClient[pb.RunContainerLayersResponse]
	ctx    context.Context
	noAck  bool
	frames int
	done   chan struct{}
}

func (s *output) Recv() (*pb.RunContainerLayersResponse, error) {
	s.frames++
	switch s.frames {
	case 1:
		return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_StdoutOutput{StdoutOutput: &pb.RunContainerLayersResponse_ConsoleOutput{Data: []byte("setup")}}}, nil
	case 2:
		if s.noAck {
			return nil, io.EOF
		}
		return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
	default:
		<-s.ctx.Done()
		close(s.done)
		return nil, s.ctx.Err()
	}
}

func fixture() (*containers, *grpcclient.AgentConnection, *appconfig.AppConfig) {
	c := &containers{state: &pb.AppContainer{AppName: "app", RunningState: pb.AppRunningState_RUNNING}, layers: []string{"layer"}}
	return c, &grpcclient.AgentConnection{ContainerService: c, Host: "unix:/test/socket"}, &appconfig.AppConfig{AppID: "app", RestartPolicy: "on-failure", Hooks: &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{Agent: "configure"}}}
}

func TestCreate(t *testing.T) {
	for _, tc := range []struct {
		name, image string
		start       bool
	}{
		{"create only", "registry/image", false}, {"registry", "registry/image", true}, {"native", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, conn, cfg := fixture()
			create := &pb.CreateContainerRequest{AppName: "app", ImageName: tc.image, Cmd: "app", Env: []string{"VAR=val"}, RestartPolicy: &pb.RestartPolicy{Mode: pb.RestartPolicyMode_NO}}
			receipt, err := Create(t.Context(), conn, cfg, deploy.Request{Start: tc.start}, create)
			if err != nil || c.created != create || receipt == nil || receipt.App != "app" || receipt.Readiness != projectready.NotChecked {
				t.Fatalf("receipt=%+v err=%v", receipt, err)
			}
			if !tc.start {
				if c.started != nil || receipt.Status != "created" {
					t.Fatalf("unexpected start: %+v", receipt)
				}
				return
			}
			if receipt.Status != "started" || c.started.GetAppName() != "app" || c.started.RestartPolicy != nil || c.start.ctx.Err() == nil {
				t.Fatalf("start=%v receipt=%+v", c.started, receipt)
			}
			md, _ := metadata.FromOutgoingContext(c.start.ctx)
			if hooks := md.Get(appconfig.PostStartAgentHookMetadataKey); len(hooks) != 1 || hooks[0] != "configure" {
				t.Fatalf("hook metadata %v", hooks)
			}
		})
	}
}

func TestCreateRejectsInvalidRequestBeforeMutation(t *testing.T) {
	c, conn, cfg := fixture()
	create := &pb.CreateContainerRequest{AppName: "other"}
	if _, err := Create(t.Context(), conn, cfg, deploy.Request{}, create); err == nil {
		t.Fatal("accepted another app")
	}
	create.AppName = "app"
	if _, err := Create(t.Context(), conn, cfg, deploy.Request{WaitReady: true}, create); err == nil {
		t.Fatal("accepted readiness without start")
	}
	conn.NoSavedIdentity = true
	if _, err := Create(t.Context(), conn, cfg, deploy.Request{Start: true}, create); err == nil || c.created != nil {
		t.Fatal("unexpected create")
	}
}

func TestReadinessFailureKeepsReceiptAndReleasesStartStream(t *testing.T) {
	c, conn, cfg := fixture()
	c.state.FailureCount = 2
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	receipt, err := Create(ctx, conn, cfg, deploy.Request{Start: true, WaitReady: true, ReadinessTimeout: 10 * time.Millisecond}, &pb.CreateContainerRequest{AppName: "app"})
	if !errors.Is(err, projectready.ErrAppCrashed) || receipt == nil || receipt.Status != projectready.StatusCrashed {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	select {
	case <-c.start.done:
	default:
		t.Fatal("drain still active after readiness failed")
	}
	if ctx.Err() != nil {
		t.Fatal("waited for parent cancellation")
	}
}

func TestReuse(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	imagebuild.SaveDeployFingerprint("app", "device", imagebuild.DeployFingerprint{InputHash: "input", LayerDiffIDs: []string{"layer"}})
	c, conn, cfg := fixture()
	req := deploy.Request{Start: true}
	reuse := func() (*deploy.Receipt, bool, error) { return TryReuse(t.Context(), conn, cfg, req, "device", "input") }
	miss := func() {
		t.Helper()
		if r, handled, err := reuse(); err != nil || handled || r != nil || c.started != nil {
			t.Fatalf("unexpected reuse: %+v %v %v", r, handled, err)
		}
	}
	req.Start = false
	miss()
	req.Start = true
	c.layers = nil
	miss()
	c.layers = []string{"layer"}
	c.state.RunningState = pb.AppRunningState_STOPPED
	c.state.AppVersion = "another"
	miss()
	c.state.AppVersion = "latest"
	c.noAck = true
	if r, handled, err := reuse(); err == nil || !handled || r != nil || c.start.ctx.Err() == nil {
		t.Fatalf("unacknowledged start: %+v %v %v", r, handled, err)
	}
	c.noAck = false
	if r, handled, err := reuse(); err != nil || !handled || r.Status != "started" || c.started.GetRestartPolicy().GetMode() != pb.RestartPolicyMode_ON_FAILURE || c.listCtx.Err() == nil {
		t.Fatalf("stopped: %+v %v %v", r, handled, err)
	}
	c.started = nil
	c.state.RunningState = pb.AppRunningState_RUNNING
	c.state.FailureCount = 2
	req.WaitReady = true
	req.ReadinessTimeout = 10 * time.Millisecond
	if r, handled, err := reuse(); err != nil || !handled || r.Status != projectready.StatusRunning || c.started != nil {
		t.Fatalf("running: %+v %v %v", r, handled, err)
	}
}
