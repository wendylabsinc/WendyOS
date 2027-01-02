package camera

import (
	"context"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// InventoryClient is the discovery subset of an agent video service.
type InventoryClient interface {
	ListVideoDevices(context.Context, *pb.ListVideoDevicesRequest, ...grpc.CallOption) (*pb.ListVideoDevicesResponse, error)
	RefreshCameras(context.Context, *pb.RefreshCamerasRequest, ...grpc.CallOption) (*pb.RefreshCamerasResponse, error)
}

// ListOptions controls discovery on the selected agent.
type ListOptions struct {
	// IncludeUnpaired also returns network cameras without a saved login.
	IncludeUnpaired bool
	// Refresh performs a discovery round. An agent that cannot refresh
	// returns Unimplemented. Use DiscoverForPairing for legacy fallback.
	Refresh bool
}

// List returns a snapshot in agent order. It filters unpaired IP cameras
// locally too, since older agents and refresh responses may include them
// regardless of the requested visibility. The caller owns the deadline.
func List(ctx context.Context, client InventoryClient, options ListOptions) ([]*pb.VideoDevice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var devices []*pb.VideoDevice
	if options.Refresh {
		resp, err := client.RefreshCameras(ctx, &pb.RefreshCamerasRequest{})
		if err != nil {
			return nil, err
		}
		devices = resp.GetDevices()
	} else {
		resp, err := client.ListVideoDevices(ctx, &pb.ListVideoDevicesRequest{IncludeUnpaired: options.IncludeUnpaired})
		if err != nil {
			return nil, err
		}
		devices = resp.GetDevices()
	}
	if options.IncludeUnpaired {
		return devices, nil
	}
	return PairedAndLocal(devices), nil
}

// PairedAndLocal returns all cameras except IP cameras without a saved
// login. An offline paired camera still belongs to this inventory.
func PairedAndLocal(devices []*pb.VideoDevice) []*pb.VideoDevice {
	kept := make([]*pb.VideoDevice, 0, len(devices))
	for _, d := range devices {
		if d.GetTransport() == pb.VideoTransport_VIDEO_TRANSPORT_IP && !d.GetHasCredentials() {
			continue
		}
		kept = append(kept, d)
	}
	return kept
}
