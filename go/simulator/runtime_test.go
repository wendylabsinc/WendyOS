package simulator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type runtimeProbe func(*http.Request) (*http.Response, error)

func (p runtimeProbe) RoundTrip(req *http.Request) (*http.Response, error) { return p(req) }

type runtimeInventory struct {
	grpc.ServerStreamingClient[pb.ListContainersResponse]
	app *pb.AppContainer
}

func (s *runtimeInventory) Recv() (*pb.ListContainersResponse, error) {
	if s.app == nil {
		return nil, io.EOF
	}
	app := s.app
	s.app = nil
	return &pb.ListContainersResponse{Container: app}, nil
}

type runtimeStarted struct {
	grpc.ServerStreamingClient[pb.RunContainerLayersResponse]
}

func (*runtimeStarted) Recv() (*pb.RunContainerLayersResponse, error) {
	return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
}

type runtimeAgent struct {
	pb.WendyContainerServiceClient
	app   *pb.AppContainer
	lists int
	start context.Context
}

func (a *runtimeAgent) ListContainers(context.Context, *pb.ListContainersRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.ListContainersResponse], error) {
	a.lists++
	return &runtimeInventory{app: a.app}, nil
}
func (a *runtimeAgent) StartContainer(ctx context.Context, req *pb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	if req.GetAppName() != a.app.GetAppName() {
		return nil, errors.New("wrong app")
	}
	a.start = ctx
	return &runtimeStarted{}, nil
}

func TestRuntimeDeployment(t *testing.T) {
	profile, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "unitree-go2-walking-v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"reuse paused", "cancel on probe", "start installed", "update", "identity mismatch", "unhealthy"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			agent := &runtimeAgent{app: &pb.AppContainer{AppName: "robot", AppVersion: "1"}}
			calls, builds := 0, 0
			client := NewSandboxClient()
			client.Transport = runtimeProbe(func(*http.Request) (*http.Response, error) {
				calls++
				if test == "cancel on probe" {
					cancel()
					return nil, context.Canceled
				}
				if test == "start installed" && calls == 1 {
					return nil, errors.New("offline")
				}
				status := RuntimeStatus{VMName: "demo", Simulation: true, ProfileVersion: profile.Version, RobotKind: profile.Kind, SourceDigest: profile.SourceDigest, PolicyBundle: profile.PolicyBundle, World: profile.World, ClockMode: profile.ClockMode, Seed: profile.Seed, VisualDetail: profile.VisualDetail, DDSIsolation: DDSIsolation(profile.Kind), Healthy: test != "unhealthy", Ready: test != "reuse paused"}
				if test == "identity mismatch" {
					status.VMName = "foreign"
				}
				raw, err := json.Marshal(status)
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			d := RuntimeDeployment{Name: "demo", Profile: profile, Port: 18000, Client: client, Containers: agent, AppID: "robot", Version: "1", RuntimeName: "demo", Provision: func(context.Context) error { builds++; return nil }}
			provisioned, err := d.Reconcile(ctx, test == "update")
			switch test {
			case "cancel on probe":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			case "identity mismatch":
				if err == nil || !strings.Contains(err.Error(), "identity") {
					t.Fatalf("identity: %v", err)
				}
			case "unhealthy":
				var unhealthy *UnhealthyRuntimeError
				if !errors.As(err, &unhealthy) {
					t.Fatalf("health: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if test == "start installed" {
				if agent.start == nil || agent.start.Err() != context.Canceled || ctx.Err() != nil || calls != 2 {
					t.Fatal("did not release detached stream independently and recheck readiness")
				}
			} else if agent.start != nil {
				t.Fatal("unexpected start")
			}
			if test == "update" {
				if builds != 1 || !provisioned || calls != 2 {
					t.Fatal("expected one deployment and a fresh readiness check")
				}
			} else if builds != 0 || provisioned {
				t.Fatal("unexpected deployment")
			}
			if test != "update" && test != "start installed" && agent.lists != 0 {
				t.Fatal("unexpected agent probe")
			}
		})
	}
}
