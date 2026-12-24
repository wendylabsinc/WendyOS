package containerops_test

import (
	"context"
	"github.com/wendylabsinc/wendy/go/containerops"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"testing"
)

type lifecycleClient struct {
	pb.WendyContainerServiceClient
	deletion *pb.DeleteContainerRequest
	output   *attachment
}

func (c *lifecycleClient) DeleteContainer(_ context.Context, r *pb.DeleteContainerRequest, _ ...grpc.CallOption) (*pb.DeleteContainerResponse, error) {
	c.deletion = r
	return &pb.DeleteContainerResponse{}, nil
}

type attachment struct {
	grpc.BidiStreamingClient[pb.AttachContainerRequest, pb.RunContainerLayersResponse]
	app    string
	closed bool
}

func (s *attachment) Send(r *pb.AttachContainerRequest) error { s.app = r.GetAppName(); return nil }
func (s *attachment) CloseSend() error                        { s.closed = true; return nil }
func (c *lifecycleClient) AttachContainer(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[pb.AttachContainerRequest, pb.RunContainerLayersResponse], error) {
	c.output = &attachment{}
	return c.output, nil
}
func TestLifecycleDefaults(t *testing.T) {
	c := &lifecycleClient{}
	if err := containerops.Delete(t.Context(), c, " ", containerops.DeleteOptions{Volumes: true}); err == nil || c.deletion != nil {
		t.Fatal("blank target")
	}
	for _, opts := range []containerops.DeleteOptions{{}, {Image: true}, {Volumes: true}} {
		if err := containerops.Delete(t.Context(), c, "viewer", opts); err != nil {
			t.Fatal(err)
		}
		if r := c.deletion; r.GetAppName() != "viewer" || r.GetDeleteImage() != opts.Image || r.GetDeleteVolumes() != opts.Volumes {
			t.Fatal(r)
		}
	}
	if _, err := containerops.AttachOutput(t.Context(), c, "viewer"); err != nil || !c.output.closed || c.output.app != "viewer" {
		t.Fatal("stdin was not closed after selection", err)
	}
}
