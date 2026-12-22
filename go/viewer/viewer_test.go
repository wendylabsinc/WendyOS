package viewer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestFailures(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ErrSignIn, "signIn"}, {status.Error(codes.Unauthenticated, "expired"), "signIn"},
		{status.Error(codes.PermissionDenied, "denied"), "failed"},
		{streamreason.New(codes.Unauthenticated, "IP", streamreason.IPCameraNoCredentials, map[string]string{"device_id": "0"}), "cameraCredentials"},
		{streamreason.New(codes.Unavailable, "restart", streamreason.CameraProducerRestarted, nil), "restart"},
		{status.Error(codes.Unavailable, "lost"), "disconnected"}, {io.EOF, "disconnected"},
		{camera.ErrAmbiguous, "ambiguous"}, {camera.ErrNotFound, "missing"}, {context.Canceled, "closed"},
	} {
		if got := Failure(fmt.Errorf("recv: %w", tc.err)); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

type live struct {
	pb.WendyVideoServiceClient
	started chan struct{}
}

func (l live) ListVideoDevices(ctx context.Context, _ *pb.ListVideoDevicesRequest, _ ...grpc.CallOption) (*pb.ListVideoDevicesResponse, error) {
	return &pb.ListVideoDevicesResponse{Devices: []*pb.VideoDevice{{StableId: "front"}, nil, {StableId: "thermal", Thermal: &pb.ThermalCamera{}}}}, ctx.Err()
}
func (l live) StreamVideo(ctx context.Context, r *pb.StreamVideoRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
	if r.StableId != "front" || r.DeviceId != 0 {
		return nil, errors.New("wrong selection")
	}
	return &waiting{ctx: ctx, started: l.started}, nil
}

type waiting struct {
	grpc.ServerStreamingClient[pb.VideoFrame]
	ctx     context.Context
	started chan struct{}
}

func (w *waiting) Recv() (*pb.VideoFrame, error) {
	close(w.started)
	<-w.ctx.Done()
	return nil, w.ctx.Err()
}
func TestDeviceCloseInterruptsBothReadsOnBorrowedConnection(t *testing.T) {
	d := New(nil, nil)
	started := make(chan struct{})
	d.video = live{started: started}
	ctx, done := context.WithTimeout(t.Context(), 3*time.Second)
	defer done()
	cams, e := d.Cameras(ctx)
	if e != nil || len(cams) != 1 {
		t.Fatalf("inventory: %v %v", cams, e)
	}
	s, e := d.Open(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	result := make(chan error, 2)
	for range 2 {
		go func() { _, e := s.Next(); result <- e }()
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	d.Close()
	d.Close()
	for range 2 {
		if e := <-result; !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	}
	if _, e = d.Cameras(ctx); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
