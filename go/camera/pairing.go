package camera

import (
	"context"
	"errors"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"time"
)

// PairingClient supplies camera discovery and saved login management.
type PairingClient interface {
	RefreshCameras(context.Context, *agentpb.RefreshCamerasRequest, ...grpc.CallOption) (*agentpb.RefreshCamerasResponse, error)
	ListVideoDevices(context.Context, *agentpb.ListVideoDevicesRequest, ...grpc.CallOption) (*agentpb.ListVideoDevicesResponse, error)
	SetCameraCredentials(context.Context, *agentpb.SetCameraCredentialsRequest, ...grpc.CallOption) (*agentpb.SetCameraCredentialsResponse, error)
	ForgetCamera(context.Context, *agentpb.ForgetCameraRequest, ...grpc.CallOption) (*agentpb.ForgetCameraResponse, error)
}

// DiscoverForPairing includes cameras with no saved credentials, including
// on agents that predate RefreshCameras.
func DiscoverForPairing(ctx context.Context, client PairingClient) ([]*agentpb.VideoDevice, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := client.RefreshCameras(ctx, &agentpb.RefreshCamerasRequest{})
	if status.Code(err) == codes.Unimplemented {
		listed, listErr := client.ListVideoDevices(ctx, &agentpb.ListVideoDevicesRequest{IncludeUnpaired: true})
		return listed.GetDevices(), listErr
	}
	return resp.GetDevices(), err
}

// Pair saves a camera login. Remote errors may echo credentials.
func Pair(ctx context.Context, client PairingClient, id uint32, username, password string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := client.SetCameraCredentials(ctx, &agentpb.SetCameraCredentialsRequest{DeviceId: id, Username: username, Password: password})
	if err != nil {
		return errors.New("saving camera login failed")
	}
	return nil
}

// Forget removes a paired camera from the agent.
func Forget(ctx context.Context, client PairingClient, id uint32) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := client.ForgetCamera(ctx, &agentpb.ForgetCameraRequest{DeviceId: id})
	return err
}
