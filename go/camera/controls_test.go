package camera_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rejectedControl struct{ pb.WendyVideoServiceClient }

func (rejectedControl) GetCameraControls(context.Context, *pb.GetCameraControlsRequest, ...grpc.CallOption) (*pb.GetCameraControlsResponse, error) {
	return &pb.GetCameraControlsResponse{Controls: []*pb.CameraControl{{Name: "gain", Mutable: true, Maximum: 8}}}, nil
}
func (rejectedControl) SetCameraControls(context.Context, *pb.SetCameraControlsRequest, ...grpc.CallOption) (*pb.SetCameraControlsResponse, error) {
	return &pb.SetCameraControlsResponse{Results: []*pb.CameraControlResult{{Name: "gain", Applied: false}}}, nil
}

func TestControlRefusalSurvivesSuccessfulRPC(t *testing.T) {
	if _, err := camera.Controls(t.Context(), rejectedControl{}, 0, "gain", 6); err == nil {
		t.Fatal("failed setting reported as applied")
	}
}

type controlClient struct {
	pb.WendyVideoServiceClient
	calls     []string
	available []*pb.CameraControl
	set       *pb.SetCameraControlsRequest
	reset     *pb.ResetCameraControlsRequest
	fail      string
}

func (c *controlClient) call(name string) error {
	c.calls = append(c.calls, name)
	if c.fail == name {
		return status.Error(codes.Unavailable, "offline")
	}
	return nil
}
func (c *controlClient) GetCameraControls(_ context.Context, req *pb.GetCameraControlsRequest, _ ...grpc.CallOption) (*pb.GetCameraControlsResponse, error) {
	return &pb.GetCameraControlsResponse{Controls: c.available}, c.call("get")
}
func (c *controlClient) SetCameraControls(_ context.Context, req *pb.SetCameraControlsRequest, _ ...grpc.CallOption) (*pb.SetCameraControlsResponse, error) {
	c.set = req
	return &pb.SetCameraControlsResponse{Results: []*pb.CameraControlResult{{Name: "gain", Applied: true}}}, c.call("set")
}
func (c *controlClient) ResetCameraControls(_ context.Context, req *pb.ResetCameraControlsRequest, _ ...grpc.CallOption) (*pb.ResetCameraControlsResponse, error) {
	c.reset = req
	return &pb.ResetCameraControlsResponse{Results: []*pb.CameraControlResult{{Name: "focus", Detail: "inactive"}}}, c.call("reset")
}
func TestApplyControlsMaintainsOrderAndPartialResults(t *testing.T) {
	for _, tt := range []struct {
		fail  string
		calls []string
		count int
	}{
		{"get", []string{"get"}, 0},
		{"set", []string{"get", "set"}, 0},
		{"reset", []string{"get", "set", "reset"}, 1},
		{"", []string{"get", "set", "reset"}, 2},
	} {
		c := &controlClient{fail: tt.fail, available: []*pb.CameraControl{{Name: "focus", Mutable: false}}}
		names := []string{"zoom", "untouched"}
		results, err := camera.ApplyControls(t.Context(), c, 7, camera.ControlChanges{
			Set: []*pb.CameraControlSetting{{Name: "gain", Value: 2}}, Persist: true, Reset: names[:1], ResetAll: true,
		})
		if !slices.Equal(c.calls, tt.calls) || len(results) != tt.count || names[1] != "untouched" {
			t.Fatalf("failure %q: calls %v results %v names %v", tt.fail, c.calls, results, names)
		}
		if tt.fail != "" {
			if status.Code(err) != codes.Unavailable {
				t.Errorf("failure %q lost status: %v", tt.fail, err)
			}
			continue
		}
		if err != nil || !results[0].Applied || results[1].Applied || results[1].Detail != "inactive" {
			t.Fatalf("outcomes %v, %v", results, err)
		}
		if !c.set.Persist || c.set.DeviceId != 7 || c.set.Controls[0].Value != 2 || c.reset.DeviceId != 7 || !slices.Equal(c.reset.Names, []string{"zoom", "focus"}) {
			t.Fatalf("set %v reset %v", c.set, c.reset)
		}
	}
}
func TestApplyControlsEmptyResetAll(t *testing.T) {
	c := &controlClient{}
	_, err := camera.ApplyControls(t.Context(), c, 1, camera.ControlChanges{ResetAll: true})
	if !errors.Is(err, camera.ErrNoControlChanges) || !slices.Equal(c.calls, []string{"get"}) {
		t.Fatalf("calls %v error %v", c.calls, err)
	}
}
func TestControlsChangeIsTemporaryAndReadsBack(t *testing.T) {
	c := &controlClient{available: []*pb.CameraControl{{Name: "gain", Value: 6, Mutable: true, Step: 2, Maximum: 8}}}
	if _, err := camera.Controls(t.Context(), c, 1, "gain", 5); err == nil || c.set != nil {
		t.Fatal("invalid step reached the camera")
	}
	got, err := camera.Controls(t.Context(), c, 1, "gain", 6)
	if err != nil || len(got) != 1 || got[0].Value != 6 || c.set.Persist || !slices.Equal(c.calls, []string{"get", "get", "set", "get"}) {
		t.Fatalf("calls %v read back %v, %v", c.calls, got, err)
	}
}

func TestParseControlAssignments(t *testing.T) {
	got, err := camera.ParseControlSettings([]string{"auto_exposure=1", "exposure_time_absolute=20"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 ||
		got[0].GetName() != "auto_exposure" || got[0].GetValue() != 1 ||
		got[1].GetName() != "exposure_time_absolute" || got[1].GetValue() != 20 {
		t.Fatalf("parsed wrong: %+v", got)
	}
}

func TestParseControlAssignments_Errors(t *testing.T) {
	for _, arg := range []string{"noequals", "=5", "gain=notanumber", "gain=", "gain=2147483648"} {
		if _, err := camera.ParseControlSettings([]string{arg}); err == nil {
			t.Errorf("expected error for %q, got nil", arg)
		}
	}
}
