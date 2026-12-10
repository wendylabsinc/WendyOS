package twinrobot

import (
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestCameraFramePositionUsesMatchedOdometryAndCameraMount(t *testing.T) {
	now := time.Now()
	offset := 2 * time.Second
	at := now.Add(-100 * time.Millisecond)
	video := &pb.UnitreeVideoFrame{ReceivedUnixNanos: at.Add(offset).UnixNano(), RtpTimestamp: 90_000}
	pose := sitenav.Pose{Position: sitenav.Point{X: 2, Y: 3}, Height: 1.3, Yaw: math.Pi / 2, Captured: at, Received: at}
	r := &SiteRobot{serial: "GO2", frame: "91e27c98-2799-4017-9daf-d4e933406154/170ca812-374d-43e9-9df9-2cb260117029",
		floorY: 3, alignedFloor: new(float64), poseHistory: []sitenav.Pose{pose}}
	r.observed.ClockOffset = offset
	r.observed.TimingUnavailable = true // The cloud's clock is independent of the odometry sample.
	r.observed.Pose = pose
	r.observed.Pose.Position.X, r.observed.Pose.Captured = 6, now
	estimate, ok := r.cameraFramePosition(video, now)
	if !ok || estimate.SourceID != "unitree:GO2:front" || estimate.SampleID != 0 ||
		estimate.AgentCaptureRealtimeNanos != uint64(video.ReceivedUnixNanos) || *estimate.NativeTimestampNanos != 1_000_000_000 {
		t.Fatalf("annotation or frame key incorrect: %+v", estimate)
	}
	p := estimate.PositionMeters
	if math.Abs(p.X-(2-objectCameraLeft)) > 1e-8 || math.Abs(p.Y-(4.3+objectCameraAboveBase)) > 1e-8 ||
		math.Abs(p.Z-(-3-objectCameraForward)) > 1e-8 {
		t.Fatalf("wrong optical center in room: %+v", p)
	}
	if _, err := estimate.Record(); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.cameraFramePosition(video, now.Add(5*time.Second)); ok {
		t.Fatal("annotated a stale frame")
	}
	r.alignedFloor = nil
	if _, ok := r.cameraFramePosition(video, now); ok {
		t.Fatal("annotated without a vertical room transform")
	}
}
