package twinrobot

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestReverseViewpointInDeadEnd(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		r, commands := readySiteRobot()
		g := r.observed.Grid
		for y := -5; y <= 5; y++ {
			g.Obstacles[sitenav.Cell{X: 5, Y: y}] = true
		}
		for x := -15; x <= 5; x++ {
			g.Obstacles[sitenav.Cell{X: x, Y: 4}] = true
			g.Obstacles[sitenav.Cell{X: x, Y: -5}] = true
		}
		owner, err := r.BeginPositionSearch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var trace ViewpointDecision
		if err = owner.DiscoveryStepWithDiagnostics(1, &trace, false); err != nil {
			t.Fatal(err)
		}
		move := r.discoveryMove
		if move == nil || move.sidestep != 0 || move.escape == nil || move.target.X >= 0 {
			t.Fatalf("expected reverse viewpoint: %+v", move)
		}
		r.stepLocked(time.Now())
		if len(commands.commands) != 1 || commands.commands[0].Forward != backtrackSpeed || commands.commands[0].Yaw != 0 || commands.commands[0].Lateral != 0 {
			t.Fatalf("first command: %v", commands.commands)
		}
		if blocked {
			// A new hazard appears in the rear stopping area.
			g.Obstacles[sitenav.Cell{X: -8, Y: 0}] = true
		} else {
			r.observed.Pose.Position = move.target
		}
		r.stepLocked(time.Now())
		if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatalf("expected stop: %v", commands.commands)
		}
		if reached := len(r.discoveryHistory.visited) == 2; reached == blocked {
			t.Fatalf("blocked=%t, reached=%t, %s", blocked, reached, r.message)
		}
		owner.Close()
	}
}
