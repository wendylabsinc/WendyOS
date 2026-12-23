package viewer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/deviceclient"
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
		{deviceclient.ErrDeviceAmbiguous, "ambiguous"}, {deviceclient.ErrDeviceMissing, "missing"},
		{deviceclient.ErrInvalid, "invalid"}, {status.Error(codes.InvalidArgument, "invalid"), "invalid"},
		{errors.Join(deviceclient.ErrStorage, context.Canceled), "storage"},
		{syscall.ECONNRESET, "disconnected"}, {context.DeadlineExceeded, "disconnected"},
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
	return &pb.ListVideoDevicesResponse{Devices: []*pb.VideoDevice{
		{StableId: "front"}, nil,
		{StableId: "thermal", Thermal: &pb.ThermalCamera{}},
		{StableId: "unpaired", Transport: pb.VideoTransport_VIDEO_TRANSPORT_IP},
	}}, ctx.Err()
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

func TestOpenContextDetachesSetup(t *testing.T) {
	d := New(nil, nil)
	defer d.Close()
	d.video = live{started: make(chan struct{})}
	setup, done := context.WithCancel(t.Context())
	defer done()
	lifetime, closeStream := context.WithCancel(t.Context())
	defer closeStream()
	s, err := d.OpenContext(setup, lifetime, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done()
	if err := s.ctx.Err(); err != nil {
		t.Fatalf("setup canceled live stream: %v", err)
	}
	if _, err := d.OpenContext(setup, lifetime, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted canceled setup: %v", err)
	}
	closeStream()
	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("lifetime did not stop stream: %v", err)
	}
}

type opening struct{ live }

func (l opening) StreamVideo(ctx context.Context, _ *pb.StreamVideoRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
	close(l.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestOpenContextInterruptsStreamCreation(t *testing.T) {
	d := New(nil, nil)
	defer d.Close()
	started := make(chan struct{})
	d.video = opening{live{started: started}}
	setup, cancel := context.WithCancel(t.Context())
	defer cancel()
	lifetime, done := context.WithTimeout(t.Context(), 3*time.Second)
	defer done()
	result := make(chan error, 1)
	go func() {
		_, err := d.OpenContext(setup, lifetime, "")
		result <- err
	}()
	select {
	case <-started:
		cancel()
	case <-lifetime.Done():
		t.Fatal("never started")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-lifetime.Done():
		t.Fatal("setup cancellation did not interrupt stream creation")
	}
}

type streamingCamera struct{ live }

func (streamingCamera) StreamVideo(ctx context.Context, req *pb.StreamVideoRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
	if req.GetStableId() != "front" || req.GetCodec() != pb.VideoCodec_VIDEO_CODEC_H264 {
		return nil, errors.New("wrong camera or codec")
	}
	return &h264Stream{ctx: ctx}, nil
}

type h264Stream struct {
	grpc.ServerStreamingClient[pb.VideoFrame]
	ctx context.Context
}

func (s *h264Stream) Recv() (*pb.VideoFrame, error) {
	return &pb.VideoFrame{Codec: pb.VideoCodec_VIDEO_CODEC_H264, Data: []byte{0, 0, 1, 0x65}}, s.ctx.Err()
}

func TestClosingOneSubscriptionKeepsSameCameraStreaming(t *testing.T) {
	d := New(nil, nil)
	defer d.Close()
	d.video = streamingCamera{}
	first, err := d.Open(t.Context(), "front")
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.Open(t.Context(), "front")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.Close()
	if _, err := first.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed subscription: %v", err)
	}
	if chunk, err := second.Next(); err != nil || string(chunk) != "\x00\x00\x01\x65" {
		t.Fatalf("surviving subscription: %x, %v", chunk, err)
	}
}
