package camera_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestIsProducerRestart(t *testing.T) {
	restart := streamreason.New(codes.Unavailable, "capture changed", streamreason.CameraProducerRestarted, nil)
	if !camera.IsProducerRestart(fmt.Errorf("receiving: %w", restart)) {
		t.Fatal("missed wrapped restart")
	}
	for _, err := range []error{nil, status.Error(codes.Unavailable, "capture changed"), missing("1")} {
		if camera.IsProducerRestart(err) {
			t.Fatalf("unexpected restart for %v", err)
		}
	}
}

type liveCamera struct {
	pb.UnimplementedWendyVideoServiceServer
	stopped chan struct{}
}

func (a *liveCamera) StreamVideo(req *pb.StreamVideoRequest, stream grpc.ServerStreamingServer[pb.VideoFrame]) error {
	if err := stream.Send(&pb.VideoFrame{Data: []byte("first")}); err != nil {
		return err
	}
	if req.GetDeviceId() == 0 {
		<-stream.Context().Done()
		close(a.stopped)
		return stream.Context().Err()
	}
	select {
	case <-a.stopped:
		return stream.Send(&pb.VideoFrame{Data: []byte("second")})
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

// exampleAgent provides an in-memory agent to the example and lifecycle test.
func exampleAgent() (*grpc.ClientConn, func()) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterWendyVideoServiceServer(server, &liveCamera{stopped: make(chan struct{})})
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///camera",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}))
	if err != nil {
		server.Stop()
		listener.Close()
		panic(err)
	}
	return conn, func() {
		conn.Close()
		server.Stop()
		listener.Close()
	}
}

func TestCancelOneSubscriptionKeepsOtherReaderAlive(t *testing.T) {
	conn, closeAgent := exampleAgent()
	defer closeAgent()
	client := pb.NewWendyVideoServiceClient(conn)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	open := func(ctx context.Context, id uint32) camera.Stream {
		t.Helper()
		s, err := camera.Open(ctx, client, &pb.StreamVideoRequest{DeviceId: id}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if f, err := s.Recv(); err != nil || string(f.GetData()) != "first" {
			t.Fatalf("initial frame = %v, %v", f, err)
		}
		return s
	}
	open(first, 0)
	other := open(ctx, 1)
	cancel()
	if f, err := other.Recv(); err != nil || string(f.GetData()) != "second" {
		t.Fatalf("remaining reader = %v, %v", f, err)
	}
}
