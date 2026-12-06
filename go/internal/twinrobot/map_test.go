package twinrobot

import (
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestMappingAndSearchStatusCannotRenewMotionLease(t *testing.T) {
	r, _ := readySiteRobot()
	expired := time.Now().Add(-time.Second)
	r.mu.Lock()
	r.heartbeat = expired
	r.mu.Unlock()
	_ = r.Status()
	r.MappingSample()
	r.mu.Lock()
	heartbeat := r.heartbeat
	r.mu.Unlock()
	if heartbeat != expired {
		t.Fatal("Linux background work renewed operator lease")
	}
	_ = r.Snapshot()
	r.mu.Lock()
	heartbeat = r.heartbeat
	r.mu.Unlock()
	if heartbeat == expired {
		t.Fatal("operator polling did not renew lease")
	}
}
func TestReleaseOperatorStopsWithoutClosingObservationStream(t *testing.T) {
	r, _ := readySiteRobot()
	r.ReleaseOperator()
	if r.ctx.Err() != nil {
		t.Fatal("operator release ended observation subscription")
	}
	if e := r.Destination(100, "room", 1, 1, true); e == nil {
		t.Fatal("released operator could move robot")
	}
}

func TestRampDestinationHeightMappingAndLoss(t *testing.T) {
	r, commands := readySiteRobot()
	r.allowUnobservedFloor = true
	stamp := time.Now()
	r.lastNavigationLog = stamp
	raw := make([]byte, 2048*16)
	for x := 0; x < 120; x++ {
		z := int(math.Round((float64(x)*.05-2)/12/.05)) + 5
		for y := 0; y < 100; y++ {
			raw[2048*z+y*16+x/8] |= 1 << uint(7-x%8)
		}
	}
	observe := func(packet *pb.UnitreeTopicMessage, now time.Time) {
		r.observed.Pose.Captured, r.observed.Pose.Received = now, now
		r.receiveObservationLocked(sitenav.CloudTopic, packet.Data, true, now, now)
	}
	observe(voxelCloudPacket(t, stamp, raw, []float64{-1.975, -1.975, -.25}), stamp)
	if err := r.Align(1, r.frame, 0, 0, 5, 0); err != nil {
		t.Fatal(err)
	}
	_, _, before := r.MappingSample()
	if len(before) == 0 {
		t.Fatal("ramp did not contribute measured geometry")
	}
	if err := r.SurfaceDestination(2, r.frame, 2, 0, 5.8, true); err == nil || r.moving || len(commands.commands) > 0 {
		t.Fatal("wrong selected height accepted")
	}
	if err := r.SurfaceDestination(3, r.frame, 2, 0, 5+2./12, true); err != nil {
		t.Fatal(err)
	}
	snapshot := r.Status()
	if len(snapshot.RouteHeights) < 2 || math.Abs(snapshot.RouteHeights[len(snapshot.RouteHeights)-1]-(5+2./12)) > .03 {
		t.Fatal("ramp destination rendered at incorrect elevation", snapshot.RouteHeights)
	}
	r.stepLocked(stamp)
	if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
		t.Fatal("ramp route did not command movement", r.message)
	}
	r.observed.Pose.Position.X = 1
	r.observed.Pose.Height += 1. / 12
	stamp = stamp.Add(10 * time.Millisecond)
	observe(voxelCloudPacket(t, stamp, raw, []float64{-1.975, -1.975, -.25}), stamp)
	if math.Abs(r.Status().FloorY-(5+1./12)) > .03 {
		t.Fatal("room elevation did not follow measured ground", r.Status().FloorY)
	}
	_, _, after := r.MappingSample()
	common := map[sitenav.Vertex]bool{}
	for _, p := range before {
		common[p] = true
	}
	overlap := 0
	for _, p := range after {
		if common[p] {
			overlap++
		}
	}
	if overlap < 10 {
		t.Fatal("shared points changed elevation between scans")
	}
	stamp = stamp.Add(10 * time.Millisecond)
	observe(mailboxCloud(t, stamp), stamp)
	if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("lost ramp continued movement")
	}
}

func TestResumeOperatorPreservesLiveAlignmentAndFencesOldOrders(t *testing.T) {
	r, transport := readySiteRobot()
	if err := r.Align(5, r.frame, 1, -2, .4, .3); err != nil {
		t.Fatal(err)
	}
	before := r.Status()
	r.ReleaseOperator()
	stopCount := len(transport.commands)
	if _, err := r.ResumeOperator("site/another-revision", 100); err == nil {
		t.Fatal("adopted alignment for a different map revision")
	}
	base, err := r.ResumeOperator("SITE/REVISION", 100)
	if err != nil {
		t.Fatal(err)
	}
	after := r.Snapshot()
	if !after.Aligned || !after.Pose || after.Frame != before.Frame || after.X != before.X || after.Z != before.Z || after.Yaw != before.Yaw || after.FloorY != before.FloorY {
		t.Fatal("live room transform changed", before, after)
	}
	r.Stop(100) // Late cleanup from the previous handle.
	if len(transport.commands) != stopCount || base <= 100 {
		t.Fatal("reattachment or old order commanded the robot")
	}
	if err := r.Destination(base+1, "SITE/REVISION", after.X, after.Z, false); err != nil {
		t.Fatal("new operator could not use the existing alignment:", err)
	}
}
