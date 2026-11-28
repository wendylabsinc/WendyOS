package twinrobot

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestDiscoveryChecksMeasuredProgressOnWatchdogTick(t *testing.T) {
	for _, phase := range []string{"turning", "braking", "settling", "advancing"} {
		t.Run(phase, func(t *testing.T) {
			start := time.Now()
			r, commands := discoveryTurnFixture(-1, start)
			at := start.Add(2070 * time.Millisecond)
			r.heartbeat, r.observed.CloudAt = at, at
			pose, move := &r.observed.Pose, r.discoveryMove
			pose.Captured, pose.Received = at.Add(-50*time.Millisecond), at
			switch phase {
			case "turning":
				pose.Yaw -= .1
			case "braking":
				pose.Yaw = math.Remainder(move.yaw+.02, 2*math.Pi)
			case "settling":
				move.turnStopping, move.turnStopAt = true, at.Add(-200*time.Millisecond)
				pose.Yaw = math.Remainder(move.yaw, 2*math.Pi)
			case "advancing":
				move.turning, move.yaw, pose.Yaw = false, 0, 0
				move.target = sitenav.Point{X: discoveryDistance}
				pose.Position.X = .03
			}
			r.stepLocked(at)
			if !r.moving || !move.progressAt.Equal(pose.Captured) {
				t.Fatalf("fresh directional progress in %s was missed: %s", phase, r.message)
			}
			if phase == "settling" && len(commands.commands) != 0 {
				t.Fatalf("sent a command before settling: %v", commands.commands)
			}
		})
	}
}

func TestDiscoveryStallReportsMeasuredPhase(t *testing.T) {
	for _, tc := range []struct{ phase, want string }{
		{"turning", "rotation 0.000/0.524 rad"},
		{"settling", "fresh stationary odometry after Stop"},
		{"advancing", "forward progress 0.000/0.400 m"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			start := time.Now()
			r, commands := discoveryTurnFixture(1, start)
			at := start.Add(2070 * time.Millisecond)
			r.heartbeat, r.observed.CloudAt = at, at
			pose, move := &r.observed.Pose, r.discoveryMove
			pose.Captured, pose.Received = at, at
			switch tc.phase {
			case "settling":
				move.turnStopping, move.turnStopAt = true, at.Add(-time.Second)
			case "advancing":
				move.turning, move.yaw, pose.Yaw = false, 0, 0
				move.target = sitenav.Point{X: discoveryDistance}
			}
			r.stepLocked(at)
			if r.moving || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP ||
				!strings.Contains(r.message, "2.07 s") || !strings.Contains(r.message, tc.want) {
				t.Fatalf("missing %s stall evidence: %s, commands=%v", tc.phase, r.message, commands.commands)
			}
		})
	}
}

func TestDiscoveryRotationJitterCannotExtendWatchdog(t *testing.T) {
	start := time.Now()
	r, commands := discoveryTurnFixture(1, start)
	move := r.discoveryMove
	for _, s := range []struct {
		ms  time.Duration
		yaw float64
	}{{500, .04}, {900, -.01}, {1500, .045}, {2000, -.005}, {2600, .045}} {
		at := start.Add(s.ms * time.Millisecond)
		r.heartbeat, r.observed.CloudAt = at, at
		pose := &r.observed.Pose
		pose.Captured, pose.Received, pose.Yaw = at, at, move.startYaw+s.yaw
		r.stepLocked(at)
	}
	if r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || !move.progressAt.Equal(start.Add(500*time.Millisecond)) {
		t.Fatalf("back-and-forth yaw kept the turn alive: %s", r.message)
	}
}

func TestDiscoveryStaleOrPreStopPoseCannotCreditRotation(t *testing.T) {
	start := time.Now()
	for _, mode := range []string{"duplicate capture", "captured before Stop", "received before Stop"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := discoveryTurnFixture(1, start)
			move, pose := r.discoveryMove, &r.observed.Pose
			at := start.Add(500 * time.Millisecond)
			r.heartbeat, r.observed.CloudAt = at, at
			pose.Captured, pose.Received = at, at
			pose.Yaw = move.startYaw + .04
			r.stepLocked(at)
			if !move.progressAt.Equal(at) {
				t.Fatal("did not credit the first fresh rotation")
			}
			next := at.Add(100 * time.Millisecond)
			r.heartbeat, r.observed.CloudAt = next, next
			pose.Yaw = move.startYaw + .1
			pose.Received = next
			if mode != "duplicate capture" {
				move.turnStopping, move.turnStopAt = true, next.Add(-time.Millisecond)
				if mode == "received before Stop" {
					pose.Captured, pose.Received = next, at
				}
			}
			r.stepLocked(next)
			if !move.progressAt.Equal(at) {
				t.Fatalf("%s credited an invalid rotation", mode)
			}
		})
	}
}
