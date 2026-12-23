package mcp

import (
	"context"
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cameraListClient struct {
	agentpb.WendyVideoServiceClient
	devices []*agentpb.VideoDevice
}

func (c *cameraListClient) ListVideoDevices(context.Context, *agentpb.ListVideoDevicesRequest, ...grpc.CallOption) (*agentpb.ListVideoDevicesResponse, error) {
	return &agentpb.ListVideoDevicesResponse{Devices: c.devices}, nil
}

func TestCameraList_Online(t *testing.T) {
	for _, tt := range []struct {
		name      string
		transport agentpb.VideoTransport
		online    bool
		want      bool
	}{
		{"legacy USB", agentpb.VideoTransport_VIDEO_TRANSPORT_USB, false, true},
		{"legacy CSI", agentpb.VideoTransport_VIDEO_TRANSPORT_CSI, false, true},
		{"legacy unclassified local", agentpb.VideoTransport_VIDEO_TRANSPORT_UNKNOWN, false, true},
		{"current USB", agentpb.VideoTransport_VIDEO_TRANSPORT_USB, true, true},
		{"offline IP with loopback node", agentpb.VideoTransport_VIDEO_TRANSPORT_IP, false, false},
		{"online IP", agentpb.VideoTransport_VIDEO_TRANSPORT_IP, true, true},
		{"offline ROS2", agentpb.VideoTransport_VIDEO_TRANSPORT_ROS2, false, false},
		{"online ROS2", agentpb.VideoTransport_VIDEO_TRANSPORT_ROS2, true, true},
		{"future transport", agentpb.VideoTransport(99), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := New(&config.Config{}, nil)
			srv.SetConn(&grpcclient.AgentConnection{VideoService: &cameraListClient{
				devices: []*agentpb.VideoDevice{{
					// Older agents may also return cameras without a saved login.
					Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_IP,
				}, {
					Name: "CC HD webcam", Path: "/dev/video0", Transport: tt.transport, Online: tt.online,
					HasCredentials: tt.transport == agentpb.VideoTransport_VIDEO_TRANSPORT_IP,
				}},
			}})

			result, err := srv.handleCameraList(context.Background(), callToolReq("camera_list", nil))
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError {
				t.Fatalf("camera_list failed: %v", result.Content)
			}
			for _, rows := range [][]map[string]any{
				listPayload(t, result, "cameras"),
				structuredMap(t, result)["cameras"].([]map[string]any),
			} {
				if len(rows) != 1 {
					t.Fatalf("got %d cameras, want 1", len(rows))
				}
				if got := rows[0]["online"]; got != tt.want {
					t.Errorf("online = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestCameraList_AbsentCamera(t *testing.T) {
	srv := New(&config.Config{}, nil)
	srv.SetConn(&grpcclient.AgentConnection{VideoService: &cameraListClient{}})
	result, err := srv.handleCameraList(context.Background(), callToolReq("camera_list", nil))
	if err != nil {
		t.Fatal(err)
	}
	if cameras := listPayload(t, result, "cameras"); len(cameras) != 0 {
		t.Fatalf("absent camera should not be listed: %v", cameras)
	}
}

type cameraControlsClient struct {
	agentpb.WendyVideoServiceClient
	set   *agentpb.SetCameraControlsRequest
	reset *agentpb.ResetCameraControlsRequest
}

func (c *cameraControlsClient) GetCameraControls(_ context.Context, req *agentpb.GetCameraControlsRequest, _ ...grpc.CallOption) (*agentpb.GetCameraControlsResponse, error) {
	if req.DeviceId != 7 {
		return nil, status.Error(codes.Unavailable, "camera offline")
	}
	return &agentpb.GetCameraControlsResponse{Controls: []*agentpb.CameraControl{{Name: "focus", Value: 3, Maximum: 9}}}, nil
}

func (c *cameraControlsClient) SetCameraControls(_ context.Context, req *agentpb.SetCameraControlsRequest, _ ...grpc.CallOption) (*agentpb.SetCameraControlsResponse, error) {
	c.set = req
	return &agentpb.SetCameraControlsResponse{Results: []*agentpb.CameraControlResult{{Name: "gain", Applied: true}}}, nil
}

func (c *cameraControlsClient) ResetCameraControls(_ context.Context, req *agentpb.ResetCameraControlsRequest, _ ...grpc.CallOption) (*agentpb.ResetCameraControlsResponse, error) {
	c.reset = req
	return &agentpb.ResetCameraControlsResponse{Results: []*agentpb.CameraControlResult{{Name: "focus", Detail: "inactive"}}}, nil
}

func TestCameraControlTools(t *testing.T) {
	c := &cameraControlsClient{}
	s := New(&config.Config{}, nil)
	s.SetConn(&grpcclient.AgentConnection{VideoService: c})
	r, err := s.handleCameraControls(t.Context(), callToolReq("camera_controls", map[string]any{"device_id": 7}))
	if err != nil || r.IsError {
		t.Fatalf("list: %v %v", r, err)
	}
	rows := listPayload(t, r, "controls")
	if len(rows) != 1 || rows[0]["name"] != "focus" || rows[0]["mutable"] != false || rows[0]["maximum"] != float64(9) {
		t.Fatalf("controls %v", rows)
	}
	r, err = s.handleCameraSetControl(t.Context(), callToolReq("camera_set_control", map[string]any{"device_id": 7, "controls": "gain=2, zoom=4", "reset_all": true}))
	if err != nil || r.IsError {
		t.Fatalf("write: %v %v", r, err)
	}
	if !c.set.GetPersist() || c.set.DeviceId != 7 || len(c.set.Controls) != 2 || c.set.Controls[1].Value != 4 || c.reset.GetDeviceId() != 7 || !slices.Equal(c.reset.Names, []string{"focus"}) {
		t.Fatalf("set %v reset %v", c.set, c.reset)
	}
	rows = listPayload(t, r, "results")
	if len(rows) != 2 || rows[0]["applied"] != true || rows[1]["applied"] != false || rows[1]["detail"] != "inactive" {
		t.Fatalf("results %v", rows)
	}
}

func TestCameraControlRefusalsBeforeMutation(t *testing.T) {
	c := &cameraControlsClient{}
	s := New(&config.Config{}, nil)
	s.SetConn(&grpcclient.AgentConnection{VideoService: c})
	for _, args := range []map[string]any{
		{"device_id": 7.5, "controls": "gain=1"},
		{"device_id": float64(1<<32 + 7), "controls": "gain=1"},
		{"device_id": 7, "controls": "gain=2,zoom=invalid"},
		{"device_id": 7},
	} {
		r, err := s.handleCameraSetControl(t.Context(), callToolReq("camera_set_control", args))
		if err != nil || !r.IsError || structuredMap(t, r)["error_code"] != "INVALID_ARGUMENT" {
			t.Fatalf("invalid %v: %v %v", args, r, err)
		}
	}
	r, err := s.handleCameraSetControl(t.Context(), callToolReq("camera_set_control", map[string]any{"device_id": 4, "controls": "gain=1", "reset_all": true}))
	if err != nil || !r.IsError || structuredMap(t, r)["error_code"] != "DEVICE_UNREACHABLE" {
		t.Fatalf("list error: %v %v", r, err)
	}
	if c.set != nil || c.reset != nil {
		t.Fatal("write after invalid request or failed lookup")
	}
}
