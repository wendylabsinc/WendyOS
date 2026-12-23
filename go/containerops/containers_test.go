package containerops_test

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/containerops"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type startClient struct {
	pb.WendyContainerServiceClient
	stream *startStream
}

func (c *startClient) StartContainer(ctx context.Context, _ *pb.StartContainerRequest, _ ...grpc.CallOption) (pb.WendyContainerService_StartContainerClient, error) {
	c.stream = &startStream{ctx: ctx}
	return c.stream, nil
}

type startStream struct {
	pb.WendyContainerService_StartContainerClient
	ctx          context.Context
	acknowledged bool
}

func (s *startStream) Recv() (*pb.RunContainerLayersResponse, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.acknowledged {
		return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_StdoutOutput{
			StdoutOutput: &pb.RunContainerLayersResponse_ConsoleOutput{},
		}}, nil
	}
	s.acknowledged = true
	return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
}

func TestDetachedStartCancelsOutputStream(t *testing.T) {
	client := &startClient{}
	parent := t.Context()
	if err := containerops.Start(parent, client, "viewer"); err != nil {
		t.Fatal(err)
	}
	if !client.stream.acknowledged || client.stream.ctx.Err() != context.Canceled {
		t.Fatal("expected the output stream to be canceled after acknowledgement")
	}
	if err := parent.Err(); err != nil {
		t.Fatalf("session canceled: %v", err)
	}
}
