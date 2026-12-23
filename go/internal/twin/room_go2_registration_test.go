package twin

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestDisplayOdometryIdentityAndContinuity(t *testing.T) {
	now := time.Now()
	tracker := go2DisplayTrack{ctx: context.Background()}
	send := func(dt time.Duration, x float64) {
		at := now.Add(dt)
		tracker.accept(&pb.UnitreeTopicMessage{ReceivedUnixNanos: at.UnixNano(), Data: []byte(fmt.Sprintf(`{"data":{"header":{"frame_id":"odom","stamp":{"sec":%d,"nanosec":%d}},"pose":{"position":{"x":%f,"y":0,"z":0.3},"orientation":{"x":0,"y":0,"z":0,"w":1}}}}`, at.Unix(), at.Nanosecond(), x))}, at)
	}
	for n := 0; n < 12; n++ {
		send(time.Duration(n)*100*time.Millisecond, 0)
	}
	token := tracker.token("room/v1", "model", now.Add(1100*time.Millisecond))
	if token == "" || token == tracker.token("room/v2", "model", now.Add(1100*time.Millisecond)) {
		t.Fatal("stationary sample must bind the room model")
	}
	tracker.anchor = &displayAnchor{frame: "room/v1", digest: "model", method: "operator_odometry", room: roomGo2Pose{2, 3, math.Pi / 2}, odom: tracker.latest.roomGo2Pose}
	send(1200*time.Millisecond, .1)
	out := roomGo2Reading{Frame: "room/v1", Digest: "model", Expires: float64(now.Add(time.Minute).Unix())}
	tracker.fill(&out, now.Add(1200*time.Millisecond))
	if out.Pose == nil || math.Abs(out.Pose.Y-3.1) > 1e-6 || out.Pose.X != 2 || out.Method != "operator_odometry" || out.SampleID != "" {
		t.Fatal(out)
	}
	send(1300*time.Millisecond, 4)
	if tracker.anchor != nil {
		t.Fatal("odometry jump retained a display anchor")
	}
	tracker.anchor = &displayAnchor{}
	send(3*time.Second, 4)
	if tracker.anchor != nil {
		t.Fatal("packet gap retained a display anchor")
	}
	tracker.anchor = &displayAnchor{}
	send(2900*time.Millisecond, 4)
	if tracker.anchor != nil {
		t.Fatal("timestamp rollback retained a display anchor")
	}
}
