package containerops

import (
	"context"
	"errors"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// DeleteOptions separates deployment removal from image and data cleanup.
// The zero value preserves both images and persistent data.
type DeleteOptions struct {
	Image   bool
	Volumes bool
}

// Delete removes the named app. Callers own confirmation and device selection.
func Delete(ctx context.Context, c pb.WendyContainerServiceClient, app string, cleanup DeleteOptions) error {
	if strings.TrimSpace(app) == "" {
		return errors.New("a container name is required")
	}
	_, err := c.DeleteContainer(ctx, &pb.DeleteContainerRequest{AppName: app, DeleteImage: cleanup.Image, DeleteVolumes: cleanup.Volumes})
	return err
}

func Stop(ctx context.Context, c pb.WendyContainerServiceClient, app string) error {
	if strings.TrimSpace(app) == "" {
		return errors.New("a container name is required")
	}
	_, err := c.StopContainer(ctx, &pb.StopContainerRequest{AppName: app})
	return err
}

// Output is the read side of an attached container.
type Output interface {
	Recv() (*pb.RunContainerLayersResponse, error)
}

// AttachOutput attaches without stdin. Half-close after selecting the app so
// the process sees EOF. Cancel ctx if you stop reading before stream EOF.
func AttachOutput(ctx context.Context, c pb.WendyContainerServiceClient, app string) (Output, error) {
	if strings.TrimSpace(app) == "" {
		return nil, errors.New("a container name is required")
	}
	stream, err := c.AttachContainer(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&pb.AttachContainerRequest{RequestType: &pb.AttachContainerRequest_AppName{AppName: app}})
	_ = stream.CloseSend()
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// Ports reads the sockets advertised by the selected container.
func Ports(ctx context.Context, c pb.WendyContainerServiceClient, app string) ([]*pb.PortEntry, error) {
	if strings.TrimSpace(app) == "" {
		return nil, errors.New("a container name is required")
	}
	response, err := c.GetContainerPorts(ctx, &pb.GetContainerPortsRequest{AppName: app})
	if err != nil {
		return nil, err
	}
	return response.GetPorts(), nil
}
