package commands

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

func TestReportControlResults_AllApplied(t *testing.T) {
	var buf bytes.Buffer
	err := reportControlResults(&buf, 0, []*agentpb.CameraControlResult{
		{Name: "auto_exposure", Applied: true},
		{Name: "exposure_time_absolute", Applied: true},
	})
	if err != nil {
		t.Fatalf("want nil error when all applied, got %v", err)
	}
	if !strings.Contains(buf.String(), "auto_exposure applied") {
		t.Fatalf("output missing confirmation: %q", buf.String())
	}
}

func TestReportControlResults_PartialFailureIsAnError(t *testing.T) {
	var buf bytes.Buffer
	err := reportControlResults(&buf, 2, []*agentpb.CameraControlResult{
		{Name: "auto_exposure", Applied: true},
		{Name: "exposure_time_absolute", Applied: false, Detail: "invalid argument"},
	})
	if err == nil {
		t.Fatalf("want an error when a control fails")
	}
	if !strings.Contains(err.Error(), "exposure_time_absolute") {
		t.Fatalf("error should name the failed control: %v", err)
	}
	if !strings.Contains(buf.String(), "NOT applied (invalid argument)") {
		t.Fatalf("output missing failure detail: %q", buf.String())
	}
}

type controlService struct {
	agentpb.UnimplementedWendyVideoServiceServer
}

func (controlService) SetCameraControls(_ context.Context, req *agentpb.SetCameraControlsRequest) (*agentpb.SetCameraControlsResponse, error) {
	ok := req.DeviceId == 7 && !req.Persist && len(req.Controls) == 1 && req.Controls[0].Name == "gain" && req.Controls[0].Value == 3
	return &agentpb.SetCameraControlsResponse{Results: []*agentpb.CameraControlResult{{Name: "gain", Applied: ok}}}, nil
}

func (controlService) ResetCameraControls(_ context.Context, req *agentpb.ResetCameraControlsRequest) (*agentpb.ResetCameraControlsResponse, error) {
	ok := req.DeviceId == 7 && len(req.Names) == 1 && req.Names[0] == "focus"
	return &agentpb.ResetCameraControlsResponse{Results: []*agentpb.CameraControlResult{{Name: "focus", Applied: ok}}}, nil
}

func TestCameraSetControlCommand(t *testing.T) {
	startUDSAgentWithOS(t, "linux", func(s *grpc.Server) { agentpb.RegisterWendyVideoServiceServer(s, controlService{}) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := newCameraSetControlCmd()
	cmd.SetArgs([]string{"7", "gain=3", "--no-persist", "--reset", " focus "})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	if out.String() != "camera 7: gain applied\ncamera 7: focus applied\n" {
		t.Fatalf("output %q", out.String())
	}
}
