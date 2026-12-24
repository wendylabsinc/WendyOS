//go:build viewerfixture

// Only contract-test builds accept an in-process video source.
package bridge

import (
	"context"
	"encoding/json"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/viewer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"net"
	"time"
)

type appFixture struct {
	pb.UnimplementedWendyContainerServiceServer
}

func (appFixture) StartContainer(req *pb.StartContainerRequest, stream grpc.ServerStreamingServer[pb.RunContainerLayersResponse]) error {
	if req.GetAppName() != "sample" {
		return status.Error(codes.NotFound, "unknown app")
	}
	return stream.Send(&pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}})
}

func (appFixture) StopContainer(_ context.Context, req *pb.StopContainerRequest) (*pb.StopContainerResponse, error) {
	if req.GetAppName() != "sample" {
		return nil, status.Error(codes.NotFound, "unknown app")
	}
	return &pb.StopContainerResponse{}, nil
}

func (appFixture) ListContainers(_ *pb.ListContainersRequest, stream grpc.ServerStreamingServer[pb.ListContainersResponse]) error {
	return stream.Send(&pb.ListContainersResponse{Container: &pb.AppContainer{AppName: "sample", AppVersion: "1.0", RunningState: pb.AppRunningState_RUNNING}})
}

type fixture struct {
	pb.UnimplementedWendyVideoServiceServer
	data  []byte
	block bool
}

func (f fixture) ListVideoDevices(context.Context, *pb.ListVideoDevicesRequest) (*pb.ListVideoDevicesResponse, error) {
	var list pb.ListVideoDevicesResponse
	for i, id := range []string{"front", "loss", "auth"} {
		list.Devices = append(list.Devices, &pb.VideoDevice{Id: uint32(i), StableId: id, Name: id})
	}
	return &list, nil
}
func (f fixture) StreamVideo(req *pb.StreamVideoRequest, s grpc.ServerStreamingServer[pb.VideoFrame]) error {
	if req.StableId == "auth" {
		return status.Error(codes.Unauthenticated, "sign in")
	}
	for {
		if e := s.Send(&pb.VideoFrame{Data: f.data}); e != nil {
			return e
		}
		// A healthy first chunk followed by a silent producer. Bound the
		// stall so a cancellation regression fails the test without hanging.
		if f.block {
			select {
			case <-s.Context().Done():
				return s.Context().Err()
			case <-time.After(10 * time.Second):
				return status.Error(codes.DeadlineExceeded, "reader was not cancelled")
			}
		}
		if req.StableId == "loss" {
			return status.Error(codes.Unavailable, "connection lost")
		}
		select {
		case <-s.Context().Done():
			return s.Context().Err()
		case <-time.After(time.Millisecond * 40):
		}
	}
}
func init() {
	connect = func(ctx context.Context, raw json.RawMessage, tenant, asset string) (*viewer.Device, error) {
		if tenant != "fixture" {
			return viewer.Connect(ctx, raw, tenant, asset)
		}
		l := bufconn.Listen(2 << 20)
		server := grpc.NewServer()
		pb.RegisterWendyContainerServiceServer(server, appFixture{})
		pb.RegisterWendyVideoServiceServer(server, fixture{data: raw, block: asset == "blocked"})
		go server.Serve(l)
		c, e := grpc.NewClient("passthrough:///fixture", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }))
		if e != nil {
			server.Stop()
			l.Close()
			return nil, e
		}
		return viewer.New(c, func() { c.Close(); server.Stop(); l.Close() }), nil
	}
}
