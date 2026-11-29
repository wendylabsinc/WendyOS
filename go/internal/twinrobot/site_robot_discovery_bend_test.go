package twinrobot

import (
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestDiscoveryWalksToViewpointAroundBend(t *testing.T) {
	r, commands := readySiteRobot()
	r.frame = ""
	// The back of Go2 starts between two obstacles. A wall ahead leaves
	// room to step out and turn, but cuts off every direct viewpoint.
	grid := r.observed.Grid
	grid.Obstacles[sitenav.Cell{X: -4, Y: 3}] = true
	grid.Obstacles[sitenav.Cell{X: -4, Y: -4}] = true
	for y := -20; y < 20; y++ {
		grid.Obstacles[sitenav.Cell{X: 15, Y: y}] = true
	}
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	move := r.discoveryMove
	if move.nextView == nil {
		t.Fatalf("expected an intermediate waypoint, got %+v", move)
	}
	bend, goal := move.target, *move.nextView
	start := time.Now()
	bendStopped, turned := false, false
	for tick := 0; tick < 120 && r.moving; tick++ {
		now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
		p := &r.observed.Pose
		r.heartbeat, p.Captured, p.Received, r.observed.CloudAt = now, now, now, now
		r.stepLocked(now)
		cmd := commands.commands[len(commands.commands)-1]
		if cmd.Command == pb.UnitreeCommand_UNITREE_COMMAND_STOP && p.Position.Distance(bend) < .05 {
			bendStopped = true
		}
		if cmd.Yaw != 0 {
			if !bendStopped {
				t.Fatal("turned before stopping at the bend")
			}
			turned = true
		}
		p.Position.X += cmd.Forward * .1 * math.Cos(p.Yaw)
		p.Position.Y += cmd.Forward * .1 * math.Sin(p.Yaw)
		p.Yaw += cmd.Yaw * .1
	}
	if !turned || r.moving || r.discoveryState != 2 || r.observed.Pose.Position.Distance(goal) > .08 || r.discoveryHistory.starts != 1 || len(r.discoveryHistory.visited) != 2 || r.frame != "" {
		t.Fatalf("detour via %+v to %+v ended at %+v, state=%d: %s", bend, goal, r.observed.Pose.Position, r.discoveryState, r.message)
	}
}
