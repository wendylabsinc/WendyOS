package camera

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/framesource"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"math"
	"testing"
)

// --- receive limit ---

// A request that names no geometry joins whatever is running, and a listing
// cannot say what that is: another consumer may have the camera pinned at a
// larger mode. Sizing from the listing's default would fail on the first Recv.
func TestRecvLimitFor_ADefaultGeometryRequestAcceptsWhateverIsRunning(t *testing.T) {
	sources := []*agentpbv2.CalibratedSource{{
		Source: "realsense:1", ColourWidth: 640, ColourHeight: 480,
		MaxFrameBytes: framesource.FrameBytes(640*3, 480, 640*2, 480),
	}}
	got := recvLimitFor(sources, "realsense:1", framesource.Options{})
	// At least the largest frame the agent will ever relay from a helper.
	if got < framesource.MaxRecordBytes {
		t.Errorf("limit = %d; a bare request joining a 1080p capture must be able to receive it", got)
	}
	// And the same figure is what the agent's size gate is told, so it cannot
	// refuse a frame the client would have accepted.
	if uint64(got) < framesource.FrameBytes(1920*3, 1080, 1920*2, 1080) {
		t.Errorf("limit = %d does not cover a 1080p RGB-D frame", got)
	}
}

func TestRecvLimitFor_LeavesTheDefaultAloneForSmallExplicitFrames(t *testing.T) {
	sources := []*agentpbv2.CalibratedSource{{
		Source: "realsense:1", ColourWidth: 640, ColourHeight: 480,
		MaxFrameBytes: framesource.FrameBytes(640*3, 480, 640*2, 480),
	}}
	if got := recvLimitFor(sources, "realsense:1", framesource.Options{Width: 320, Height: 240}); got != defaultClientRecvBytes {
		t.Errorf("limit = %d, want the grpc default %d", got, defaultClientRecvBytes)
	}
}

// The agent's estimate fails closed on an absurd geometry; the client's limit
// must not wrap on top of it.
func TestRecvLimitFor_DoesNotWrapOnAnAbsurdGeometry(t *testing.T) {
	sources := []*agentpbv2.CalibratedSource{{
		Source: "realsense:1", ColourWidth: 640, ColourHeight: 480,
		MaxFrameBytes: framesource.FrameBytes(640*3, 480, 640*2, 480),
	}}
	got := recvLimitFor(sources, "realsense:1", framesource.Options{Width: 1 << 31, Height: 1 << 31})
	if got != math.MaxInt32 {
		t.Errorf("limit = %d, want the ceiling %d", got, math.MaxInt32)
	}
}

// One frame is one gRPC message, and a 1080p colour plane alone exceeds the
// 4 MiB default. A client that does not raise its limit cannot receive the
// stream it just asked for.
func TestRecvLimitFor_RaisesTheLimitForALargeCapture(t *testing.T) {
	sources := []*agentpbv2.CalibratedSource{{
		Source: "realsense:1", ColourWidth: 640, ColourHeight: 480,
		MaxFrameBytes: framesource.FrameBytes(640*3, 480, 640*2, 480),
	}}
	got := recvLimitFor(sources, "realsense:1", framesource.Options{Width: 1920, Height: 1080})
	if got <= defaultClientRecvBytes {
		t.Fatalf("limit = %d; a 1920x1080 RGB-D frame does not fit the default", got)
	}
	// And it is at least as large as the figure the agent will compare against,
	// so the two sides cannot disagree about whether the stream is servable.
	want := framesource.FrameBytesFor(sources[0], framesource.Options{Width: 1920, Height: 1080})
	if uint64(got) < want {
		t.Errorf("limit %d is below the agent's own estimate %d", got, want)
	}
}

func TestRecvLimitFor_UnknownSourceFallsBackToTheDefault(t *testing.T) {
	if got := recvLimitFor(nil, "nothing", framesource.Options{Width: 64, Height: 48}); got != defaultClientRecvBytes {
		t.Errorf("limit = %d", got)
	}
}
