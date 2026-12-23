package camera

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ListControls returns the camera's current settings and accepted ranges,
// including controls temporarily disabled by the current mode. Agents without
// this operation return codes.Unimplemented.
func ListControls(ctx context.Context, client pb.WendyVideoServiceClient, id uint32) ([]*pb.CameraControl, error) {
	response, err := client.GetCameraControls(ctx, &pb.GetCameraControlsRequest{DeviceId: id})
	if err != nil {
		return nil, err
	}
	return response.GetControls(), nil
}

// ControlChanges describes a batch for one camera. Set runs first, followed
// by Reset. Reset removes saved values even when Persist is false.
type ControlChanges struct {
	Set []*pb.CameraControlSetting
	// Persist reapplies the new values when capture restarts.
	Persist bool
	Reset   []string
	// ResetAll includes controls currently disabled by another setting.
	ResetAll bool
}

// ErrNoControlChanges means the batch would send no writes. This also
// occurs when ResetAll is the only operation and the camera has no controls.
var ErrNoControlChanges = errors.New("no camera controls to set or reset")

// ApplyControls sends a batch to the camera identified by its current numeric
// ID. Check Applied on each result, even when err is nil. Set and reset are
// separate requests. If reset fails, the set results are returned with the
// error and the agent may already have persisted those changes.
func ApplyControls(ctx context.Context, client pb.WendyVideoServiceClient, id uint32, changes ControlChanges) ([]*pb.CameraControlResult, error) {
	names := slices.Clip(changes.Reset)
	if changes.ResetAll {
		available, err := ListControls(ctx, client, id)
		if err != nil {
			return nil, fmt.Errorf("getting camera controls: %w", err)
		}
		for _, c := range available {
			names = append(names, c.GetName())
		}
	}
	if len(changes.Set) == 0 && len(names) == 0 {
		return nil, ErrNoControlChanges
	}
	var results []*pb.CameraControlResult
	if len(changes.Set) > 0 {
		response, err := client.SetCameraControls(ctx, &pb.SetCameraControlsRequest{
			DeviceId: id, Controls: changes.Set, Persist: changes.Persist,
		})
		if err != nil {
			return nil, fmt.Errorf("setting camera controls: %w", err)
		}
		results = append(results, response.GetResults()...)
	}
	if len(names) > 0 {
		response, err := client.ResetCameraControls(ctx, &pb.ResetCameraControlsRequest{DeviceId: id, Names: names})
		if err != nil {
			return results, fmt.Errorf("resetting camera controls: %w", err)
		}
		results = append(results, response.GetResults()...)
	}
	return results, nil
}

// ParseControlSettings converts name=value assignments into a batch of
// signed 32-bit control values. The camera determines the supported range.
func ParseControlSettings(assignments []string) ([]*pb.CameraControlSetting, error) {
	out := make([]*pb.CameraControlSetting, 0, len(assignments))
	for _, a := range assignments {
		name, val, ok := strings.Cut(a, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("expected name=value, got %q", a)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("control %q: value %q is not an integer", name, val)
		}
		out = append(out, &pb.CameraControlSetting{Name: name, Value: int32(n)})
	}
	return out, nil
}

// Controls reads the current control settings. A nonempty name first applies
// a single nonpersistent change after checking the range and step. Use the
// numeric ID from a current inventory of the selected device.
func Controls(ctx context.Context, client pb.WendyVideoServiceClient, camera uint32, name string, value int32) ([]*pb.CameraControl, error) {
	if name != "" {
		available, err := ListControls(ctx, client, camera)
		if err != nil {
			return nil, err
		}
		valid := false
		for _, c := range available {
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
		results, err := ApplyControls(ctx, client, camera, ControlChanges{Set: []*pb.CameraControlSetting{{Name: name, Value: value}}})
		if err != nil {
			return nil, err
		}
		// An agent may acknowledge the RPC but reject the requested change.
		// Older agents return no results, so still read back their state.
		for _, setting := range results {
			if !setting.GetApplied() {
				return nil, errors.New("camera control was not applied")
			}
		}
	}
	controls, err := ListControls(ctx, client, camera)
	if name == "" && status.Code(err) == codes.Unimplemented {
		return nil, nil
	}
	return controls, err
}
