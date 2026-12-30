package deploy_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type imageAgent struct {
	pb.UnimplementedWendyContainerServiceServer
	unary, starts atomic.Int32
}

func (a *imageAgent) CreateContainer(ctx context.Context, req *pb.CreateContainerRequest) (*pb.CreateContainerResponse, error) {
	a.unary.Add(1)
	return &pb.CreateContainerResponse{}, nil
}
func (a *imageAgent) CreateContainerWithProgress(req *pb.CreateContainerRequest, s grpc.ServerStreamingServer[pb.CreateContainerProgressResponse]) error {
	if req.AppName == "legacy" {
		return status.Error(codes.Unimplemented, "no progress support")
	}
	if err := s.Send(&pb.CreateContainerProgressResponse{ResponseType: &pb.CreateContainerProgressResponse_Progress{Progress: &pb.CreateContainerProgress{}}}); err != nil {
		return err
	}
	switch req.AppName {
	case "partial":
		return status.Error(codes.Unimplemented, "unexpected error after mutation")
	case "incomplete":
		return nil
	}
	return s.Send(&pb.CreateContainerProgressResponse{ResponseType: &pb.CreateContainerProgressResponse_Completed{Completed: &pb.CreateContainerResponse{}}})
}

func (a *imageAgent) StartContainer(req *pb.StartContainerRequest, s grpc.ServerStreamingServer[pb.RunContainerLayersResponse]) error {
	a.starts.Add(1)
	if req.AppName == "silent" {
		return nil
	}
	if err := s.Send(&pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}); err != nil {
		return err
	}
	<-s.Context().Done()
	return s.Context().Err()
}

func TestRunImage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := grpc.NewServer()
	agent := new(imageAgent)
	pb.RegisterWendyContainerServiceServer(srv, agent)
	ln := bufconn.Listen(1 << 20)
	go srv.Serve(ln)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewWendyContainerServiceClient(conn)
	seen := 0
	opts := deploy.Options{Creation: deploy.Creation{Progress: func(*pb.CreateContainerProgress) { seen++ }}}
	run := func(app string) (deploy.Receipt, error) {
		return deploy.Run(ctx, client, &pb.CreateContainerRequest{AppName: app, ImageName: "example:1"}, opts)
	}
	if _, err = run("partial"); status.Code(err) != codes.Unimplemented {
		t.Fatal(err)
	}
	if _, err = run("incomplete"); !errors.Is(err, deploy.ErrIncomplete) {
		t.Fatal(err)
	}
	if agent.unary.Load() != 0 || agent.starts.Load() != 0 || seen != 2 {
		t.Fatal("replayed a partial deployment")
	}
	if _, err = run("silent"); err == nil {
		t.Fatal("start was not acknowledged")
	}
	if r, err := run("legacy"); err != nil || agent.unary.Load() != 1 || r.Status != "started" || r.Readiness != "not_checked" {
		t.Fatal(r, err)
	}
	opts.Ready = func(context.Context) error { return deploy.ErrTimeout }
	if r, err := run("cold"); !errors.Is(err, deploy.ErrTimeout) || r.Status != "not_ready" {
		t.Fatal(r, err)
	}
	opts.Ready = func(context.Context) error { return nil }
	if r, err := run("hot"); err != nil || r.Status != "ready" || r.Readiness != "passed" {
		t.Fatal(r, err)
	}
	cancel()
	if _, err := run("cancelled"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
