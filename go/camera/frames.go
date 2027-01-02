package camera

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/framesource"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"math"
)

// OpenCalibrated uses the source inventory to negotiate a receive limit
// matching the requested geometry. Cancel ctx when playback stops.
func OpenCalibrated(ctx context.Context, client agentpbv2.WendyCalibratedFrameServiceClient, sources []*agentpbv2.CalibratedSource, source string, width, height, fps uint32, required []agentpbv2.FrameRequirement) (grpc.ServerStreamingClient[agentpbv2.CalibratedFrame], error) {
	geometry := framesource.Options{Width: width, Height: height, Framerate: fps}
	limit := recvLimitFor(sources, source, geometry)

	req := &agentpbv2.StreamCalibratedFramesRequest{
		Source:        source,
		Width:         width,
		Height:        height,
		Framerate:     fps,
		Require:       required,
		MaxFrameBytes: uint64(limit),
	}
	return client.StreamCalibratedFrames(ctx, req,
		grpc.MaxCallRecvMsgSize(limit))
}

// recvLimitSlack is added to a source's own frame-size estimate when sizing the
// client's receive limit. The agent's figure is an estimate scaled by pixel
// count; a frame a few hundred kilobytes over it must still arrive.
const recvLimitSlack = 512 * 1024

// recvLimitFor sizes this client's per-message receive limit from what the
// device said its frames cost. One frame is one gRPC message and grpc-go's
// default limit is 4 MiB, which a 1080p colour plane alone exceeds — so a
// client that does not raise it cannot receive the stream it just asked for.
//
// A request that names no geometry joins whatever the source is already
// capturing, and a listing cannot say what that is: another consumer may have
// the camera pinned at a larger mode than its default, and sizing from the
// default would fail on the first Recv -- the exact failure the limit exists
// to prevent. The largest frame the agent relays is bounded by
// framesource.MaxRecordBytes, so a joining request accepts up to that.
func recvLimitFor(sources []*agentpbv2.CalibratedSource, name string, opts framesource.Options) int {
	if opts.IsDefault() {
		return framesource.MaxRecordBytes + recvLimitSlack
	}
	largest := uint64(0)
	for _, s := range sources {
		if name != "" && s.GetSource() != name {
			continue
		}
		if n := framesource.FrameBytesFor(s, opts); n > largest {
			largest = n
		}
	}
	if largest > math.MaxInt32-recvLimitSlack {
		return math.MaxInt32
	}
	limit := largest + recvLimitSlack
	if limit < defaultClientRecvBytes {
		return defaultClientRecvBytes
	}
	return int(limit)
}

// defaultClientRecvBytes mirrors grpc-go's own default, so a device that
// reported nothing useful leaves the limit exactly where it was.
const defaultClientRecvBytes = 4 * 1024 * 1024
