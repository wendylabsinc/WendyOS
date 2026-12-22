package camera_test

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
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
