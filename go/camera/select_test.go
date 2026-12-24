package camera_test

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestSelect(t *testing.T) {
	zero := &pb.VideoDevice{Id: 0, StableId: "front"}
	rear := &pb.VideoDevice{Id: 2, StableId: "rear"}
	moved := &pb.VideoDevice{Id: 3, StableId: "front"}
	for _, tc := range []struct {
		name   string
		list   []*pb.VideoDevice
		stable string
		want   *pb.VideoDevice
		err    error
	}{
		{"none", nil, "", nil, camera.ErrNotFound},
		{"sole camera", []*pb.VideoDevice{zero}, "", zero, nil},
		{"needs a choice", []*pb.VideoDevice{zero, rear}, "", nil, camera.ErrAmbiguous},
		{"ignore nil", []*pb.VideoDevice{nil, rear, zero}, "front", zero, nil},
		{"unplugged", []*pb.VideoDevice{rear}, "front", nil, camera.ErrNotFound},
		{"duplicate", []*pb.VideoDevice{zero, moved}, "front", nil, camera.ErrAmbiguous},
		{"renumbered", []*pb.VideoDevice{{Id: 0, StableId: "rear"}, moved}, "front", moved, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := camera.Select(tc.list, tc.stable); got != tc.want || err != tc.err {
				t.Fatalf("Select = (%v, %v), want (%v, %v)", got, err, tc.want, tc.err)
			}
		})
	}
}
