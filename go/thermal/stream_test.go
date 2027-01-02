package thermal_test

import (
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/thermal"
	"google.golang.org/protobuf/proto"
)

func TestStreamRequest(t *testing.T) {
	advertised := &pb.ThermalCamera{Adapter: "future", CaptureWidth: 640, CaptureHeight: 480}
	for _, tc := range []struct {
		name          string
		device        *pb.VideoDevice
		adapter       string
		width, height uint32
	}{
		{"reported capability", &pb.VideoDevice{Id: 3, StableId: "by-id:one", Name: "TC001", Thermal: advertised}, "future", 0, 0},
		{"legacy combined planes", &pb.VideoDevice{Id: 0, StableId: "by-id:two", Name: "TC001"}, thermal.TOPDONTC001, 256, 384},
		{"legacy device default", &pb.VideoDevice{Id: 1, Name: "PureThermal"}, thermal.PureThermal, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, profile := thermal.StreamRequest(tc.device)
			want := &pb.StreamVideoRequest{DeviceId: tc.device.Id, StableId: tc.device.StableId, Codec: pb.VideoCodec_VIDEO_CODEC_RAW, AdaptiveFramerate: true, Width: tc.width, Height: tc.height}
			if !proto.Equal(req, want) || profile.GetAdapter() != tc.adapter {
				t.Fatalf("request %v, profile %v", req, profile)
			}
		})
	}
	for _, device := range []*pb.VideoDevice{nil, {Name: "ordinary camera", PixelFormats: []string{"YUYV"}}} {
		if req, profile := thermal.StreamRequest(device); req != nil || profile != nil {
			t.Fatalf("unexpected thermal request %v, profile %v", req, profile)
		}
	}
}
