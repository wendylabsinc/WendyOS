//go:build js && wasm

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type operationContainers struct {
	pb.WendyContainerServiceClient
	image, app string
	stopped    bool
}

func (c *operationContainers) CreateContainer(_ context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.CreateContainerResponse, error) {
	c.image, c.app = r.ImageName, r.AppName
	return &pb.CreateContainerResponse{}, nil
}
func (c *operationContainers) StopContainer(_ context.Context, r *pb.StopContainerRequest, _ ...grpc.CallOption) (*pb.StopContainerResponse, error) {
	c.stopped = true
	c.app = r.AppName
	return &pb.StopContainerResponse{}, nil
}
func (c *operationContainers) StartContainer(context.Context, *pb.StartContainerRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	return nil, errors.New("start refused")
}

type otaAgent struct {
	pb.WendyAgentServiceClient
	artifact string
}

func (c *otaAgent) GetAgentVersion(context.Context, *pb.GetAgentVersionRequest, ...grpc.CallOption) (*pb.GetAgentVersionResponse, error) {
	return &pb.GetAgentVersionResponse{Os: "wendyos", Version: "agent-dev", OsVersion: proto.String("WendyOS-0.20.2"), DeviceType: proto.String("thor"), StorageMedium: proto.String("nvme")}, nil
}
func (c *otaAgent) UpdateOS(_ context.Context, r *pb.UpdateOSRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.UpdateOSResponse], error) {
	c.artifact = r.ArtifactUrl
	return nil, errors.New("update refused")
}

type testCatalog struct{}

func (testCatalog) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `{"devices":{"thor":{"latest":"0.21.0","manifest_path":"manifests/thor.json"}}}`
	if strings.HasSuffix(r.URL.Path, "thor.json") {
		body = `{"versions":{"0.21.0":{"ota_update_path":"sd.wendy","nvme_ota_update_path":"nvme.wendy"}}}`
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type onlineAgent struct {
	v2.WendyAgentUpdateServiceClient
	started string
}

func (c *onlineAgent) CheckOnlineUpdate(context.Context, *v2.CheckOnlineUpdateRequest, ...grpc.CallOption) (*v2.OnlineUpdateStatus, error) {
	return &v2.OnlineUpdateStatus{UpdateAvailable: true, LatestVersion: "2026.11", InstalledVersion: "2026.10"}, nil
}
func (c *onlineAgent) StartOnlineUpdate(_ context.Context, req *v2.StartOnlineUpdateRequest, _ ...grpc.CallOption) (*v2.OnlineUpdateStatus, error) {
	c.started = req.Version
	return &v2.OnlineUpdateStatus{Phase: "downloading"}, nil
}

func TestDeviceOperations(t *testing.T) {
	ctx := context.Background()
	c := &operationContainers{}
	agent := &otaAgent{}
	conn := &grpcclient.AgentConnection{ContainerService: c, AgentService: agent}
	if _, err := runDeviceOperation(ctx, conn, deviceOperation{Action: "deploy", Image: "redis:7", App: "cache"}); err != nil || c.app != "cache" || c.image != "docker.io/library/redis:7" {
		t.Fatalf("deploy: %v %+v", err, c)
	}
	if _, err := runDeviceOperation(ctx, conn, deviceOperation{Action: "restart", App: "cache"}); err == nil || !c.stopped || !strings.Contains(err.Error(), "Stopped the app") {
		t.Fatalf("partial restart: %v", err)
	}
	old := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: testCatalog{}}
	t.Cleanup(func() { http.DefaultClient = old })
	if _, err := runDeviceOperation(ctx, conn, deviceOperation{Action: "update_os", Version: "0.20.1"}); err == nil || agent.artifact != "" {
		t.Fatal("accepted a stale OS approval")
	}
	if _, err := runDeviceOperation(ctx, conn, deviceOperation{Action: "update_os", Version: "0.21.0"}); err == nil || agent.artifact != catalog+"nvme.wendy" {
		t.Fatalf("wrong artifact or unreported failure: %q %v", agent.artifact, err)
	}
	online := &onlineAgent{}
	if _, err := agentOperation(ctx, online, deviceOperation{Action: "update_agent", Version: "2026.09"}); err == nil || online.started != "" {
		t.Fatal("accepted stale agent release")
	}
	if out, err := agentOperation(ctx, online, deviceOperation{Action: "update_agent", Version: "2026.11"}); err != nil || online.started != "2026.11" || out["phase"] != "downloading" {
		t.Fatalf("agent status: %+v %v", out, err)
	}
}
