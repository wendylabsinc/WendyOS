package twinrobot

import (
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Camera frames carry a gateway receipt time, not an absolute exposure time.
// Match it to measured odometry and retain the original index timestamps.
func (r *SiteRobot) cameraFramePosition(video *pb.UnitreeVideoFrame, now time.Time) (recording.CameraFramePosition, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var annotation recording.CameraFramePosition
	room, revision, ok := strings.Cut(r.frame, "/")
	if !ok || room == "" || revision == "" || r.closed || r.alignedFloor == nil ||
		r.observed.PoseFault != "" || video.ReceivedUnixNanos <= 0 {
		return annotation, false
	}
	at := time.Unix(0, video.ReceivedUnixNanos).Add(-r.observed.ClockOffset)
	if !sitenav.Fresh(at, now) || !sitenav.Fresh(r.observed.Pose.Captured, now) {
		return annotation, false
	}
	pose := r.observed.Pose
	for _, p := range r.poseHistory {
		if p.Captured.Sub(at).Abs() < pose.Captured.Sub(at).Abs() {
			pose = p
		}
	}
	// The odometry receiver already validates stance above the measured floor.
	// Its absolute height can increase as the robot walks up a ramp.
	if pose.Captured.Sub(at).Abs() > 150*time.Millisecond {
		return annotation, false
	}
	// Rotate the same body-mounted optical center used for image projection
	// into odometry, then transform odometry into the Y-up room frame.
	sr, cr := math.Sincos(pose.Roll)
	sp, cp := math.Sincos(pose.Pitch)
	sy, cy := math.Sincos(pose.Yaw)
	left := cr*objectCameraLeft - sr*objectCameraAboveBase
	up := sr*objectCameraLeft + cr*objectCameraAboveBase
	forward := cp*objectCameraForward + sp*up
	point := r.alignment.ToSite(sitenav.Point{
		X: pose.Position.X + cy*forward - sy*left,
		Y: pose.Position.Y + sy*forward + cy*left,
	})
	height := r.roomHeight(pose.Height - sp*objectCameraForward + cp*up)
	rtpNanos := int64(video.RtpTimestamp) * int64(time.Second) / 90_000
	return recording.CameraFramePosition{
		SourceID: "unitree:" + r.serial + ":front", AgentCaptureRealtimeNanos: uint64(video.ReceivedUnixNanos),
		NativeTimestampNanos: &rtpNanos, RoomID: room, ModelRevision: revision,
		PositionMeters: recording.PositionMeters{X: point.X, Y: height, Z: -point.Y},
		Estimator:      "go2-odometry-front-mount-v1",
	}, true
}
