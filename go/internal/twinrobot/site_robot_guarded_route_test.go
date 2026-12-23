package twinrobot

import (
	"errors"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestGuardedRouteStopsOnThermalLoss(t *testing.T) {
	r, wire := readySiteRobot()
	var fault error
	guard := func() error { return fault }
	if err := r.GuardedSurfaceDestination(1, r.frame, 2, 0, 0, guard); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if len(wire.commands) != 1 || wire.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
		t.Fatal(wire.commands)
	}
	fault = errors.New("Temperature telemetry expired.")
	r.stepLocked(time.Now())
	if r.moving || r.routeGuard != nil || len(wire.commands) != 2 || wire.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal(wire.commands)
	}
	if err := r.GuardedSurfaceDestination(2, r.frame, 2, 0, 0, guard); err == nil {
		t.Fatal("hot route accepted")
	}
}
