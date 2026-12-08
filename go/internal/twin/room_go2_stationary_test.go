package twin

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func stationaryTestMotion(at time.Time, move, turn float64) *pb.UnitreeTopicMessage {
	return &pb.UnitreeTopicMessage{Topic: sitenav.PoseTopic, ReceivedUnixNanos: at.UnixNano(), Data: []byte(fmt.Sprintf(`{"topic":"%s","data":{"stamp":{"sec":%d,"nanosec":%d},"velocity":[%.5f,0,-0.01],"yaw_speed":%.5f,"imu_state":{"gyroscope":[0,0,%.5f]}}}`, sitenav.PoseTopic, at.Unix(), at.Nanosecond(), move, turn, turn))}
}

func TestStationaryRoomHoldNeedsFreshOdometryAndMotion(t *testing.T) {
	now := time.Now()
	area := displayregistration.Aisle{Heading: 0, WallSide: -.5, CupboardSide: -.2, CupboardStart: 0, CounterSide: .4, CounterEnd: -.1}
	tr := go2DisplayTrack{ctx: context.Background()}
	tr.anchor = &displayAnchor{frame: "room", digest: "saved", method: "assisted_lidar_odometry", room: roomGo2Pose{-1.2, 0, 1.4}, aisle: &area, checked: now}
	tick := func(at time.Time, dx, yaw float64, move, turn float64) {
		tr.latest = displaySample{roomGo2Pose: roomGo2Pose{dx, 0, yaw}, at: at, received: at}
		tr.acceptMotion(stationaryTestMotion(at, move, turn), at)
	}
	for i := 0; i <= 12; i++ {
		tick(now.Add(time.Duration(i)*50*time.Millisecond), 0, 0, .001, .012)
	}
	scene := make([]byte, 32*18)
	for i := range scene {
		scene[i] = byte(i % 193)
	}
	tr.lockStationary(scene, now.Add(600*time.Millisecond))
	if !tr.anchor.held {
		t.Fatal("did not acquire stationary pose")
	}
	last := now.Add(2 * time.Minute)
	for i := 13; i <= 2400; i++ {
		frac := float64(i) / 2400
		tick(now.Add(time.Duration(i)*50*time.Millisecond), .02*frac, .01*frac, .001, .012)
		if i%600 == 0 {
			at := tr.latest.at
			tr.acceptStationaryScene(tr.anchor, scene, at, at)
		}
	}
	var out roomGo2Reading
	out.Frame, out.Digest, out.Expires = "room", "saved", float64(now.Unix())
	tr.fill(&out, last)
	if !tr.stationaryRoomLocked("room", "saved", last) || out.Pose == nil || *out.Pose != tr.anchor.room || out.TrackingState != "stationary_locked" || out.RegistrationExpires != 0 || out.Registered != float64(now.UnixMilli())/1000 || out.Observed != float64(last.UnixMilli())/1000 || out.Expires <= out.Observed {
		t.Fatal(out)
	}
	if tr.stationaryRoomLocked("room", "other", last) || tr.stationaryRoomLocked("room", "saved", last.Add(time.Second)) {
		t.Fatal("stale or foreign-room lock")
	}
	tr.latest.Heading = 5 * math.Pi / 180
	out = roomGo2Reading{Frame: "room", Digest: "saved"}
	tr.fill(&out, last)
	if out.Pose != nil {
		t.Fatal("continued to attest an unverified heading change")
	}
	// Fast IMU turn independently releases a pose even with zero translation.
	tick(last.Add(50*time.Millisecond), .02, .1, 0, .45)
	if tr.anchor != nil {
		t.Fatal("turn failed to release lock")
	}
}

func TestStationaryHoldReleasesOnKinematicsGapOrTranslation(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name  string
		delta time.Duration
		speed float64
	}{{"missing observations", time.Second, 0}, {"translation", 50 * time.Millisecond, .12}} {
		t.Run(c.name, func(t *testing.T) {
			tr := go2DisplayTrack{ctx: context.Background(), anchor: &displayAnchor{held: true}, motion: displayMotion{at: now, received: now, quietSince: now.Add(-time.Second), quiet: true}}
			at := now.Add(c.delta)
			tr.acceptMotion(stationaryTestMotion(at, c.speed, 0), at)
			if tr.anchor != nil {
				t.Fatal("obsolete hold survived")
			}
		})
	}
}

func TestStationarySceneWitnessGraceAndContradiction(t *testing.T) {
	now := time.Now()
	original := make([]byte, 32*18)
	changed := make([]byte, len(original))
	for i := range original {
		original[i] = byte(i % 163)
		changed[i] = 255 - original[i]
	}
	a := &displayAnchor{held: true, sceneAt: now, checked: now, appearance: original}
	tr := go2DisplayTrack{ctx: context.Background(), anchor: a, latest: displaySample{at: now, received: now}}
	tr.acceptStationaryScene(a, nil, now.Add(time.Second), now.Add(time.Second))
	if tr.anchor == nil || !a.sceneAt.Equal(now) {
		t.Fatal("missing frame erased or renewed hold")
	}
	tr.acceptStationaryScene(a, changed, now.Add(2*time.Second), now.Add(2*time.Second))
	if tr.anchor == nil {
		t.Fatal("single occlusion erased hold")
	}
	tr.acceptStationaryScene(a, original, now.Add(3*time.Second), now.Add(3*time.Second))
	if tr.anchor == nil || !a.sceneAt.Equal(now.Add(3*time.Second)) || !a.checked.Equal(now) {
		t.Fatal("scene corroboration changed independent registration")
	}
	tr.acceptStationaryScene(a, original, now.Add(4*time.Second), now.Add(6*time.Second))
	if !a.sceneAt.Equal(now.Add(3 * time.Second)) {
		t.Fatal("slow, expired frame renewed witness")
	}
	tr.acceptStationaryScene(a, changed, now.Add(7*time.Second), now.Add(7*time.Second))
	tr.acceptStationaryScene(a, changed, now.Add(10*time.Second), now.Add(10*time.Second))
	if tr.anchor != nil {
		t.Fatal("repeated contradictory scene should revoke")
	}
}

func TestManualDisplayPoseUsesFreshOdomWhenOtherSensorsMissing(t *testing.T) {
	now := time.Now()
	tr := go2DisplayTrack{ctx: context.Background(), latest: displaySample{at: now, received: now}, anchor: &displayAnchor{frame: "room", digest: "saved", method: "operator_odometry"}}
	out := roomGo2Reading{Frame: "room", Digest: "saved"}
	tr.fill(&out, now)
	if out.Pose == nil || out.Expires <= out.Observed || out.Observed != float64(now.UnixMilli())/1000 || out.Camera || out.Lidar {
		t.Fatal(out)
	}
}
