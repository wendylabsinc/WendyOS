package camera

import (
	"context"
	"errors"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Controls reads the current control settings. A nonempty name first applies
// a single nonpersistent change after checking the range and step. Use the
// numeric ID from a current inventory of the selected device.
func Controls(ctx context.Context, client pb.WendyVideoServiceClient, camera uint32, name string, value int32) ([]*pb.CameraControl, error) {
	if name != "" {
		available, err := client.GetCameraControls(ctx, &pb.GetCameraControlsRequest{DeviceId: camera})
		if err != nil {
			return nil, err
		}
		valid := false
		for _, c := range available.GetControls() {
			if c == nil {
				continue
			}
			step := max(int64(1), int64(c.Step))
			if c.Name == name && c.Mutable && value >= c.Minimum && value <= c.Maximum && (int64(value)-int64(c.Minimum))%step == 0 {
				valid = true
				break
			}
		}
		if !valid {
			return nil, errors.New("camera control is unavailable or value is outside its supported range")
		}
		result, err := client.SetCameraControls(ctx, &pb.SetCameraControlsRequest{DeviceId: camera, Controls: []*pb.CameraControlSetting{{Name: name, Value: value}}})
		if err != nil {
			return nil, err
		}
		// An agent may acknowledge the RPC but reject the requested change.
		// Older agents return no results, so still read back their state.
		for _, setting := range result.GetResults() {
			if !setting.GetApplied() {
				return nil, errors.New("camera control was not applied")
			}
		}
	}
	response, err := client.GetCameraControls(ctx, &pb.GetCameraControlsRequest{DeviceId: camera})
	if name == "" && status.Code(err) == codes.Unimplemented {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return response.GetControls(), nil
}
