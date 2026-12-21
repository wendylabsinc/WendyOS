package twinrobot

import (
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestManualControllerRejectsInvalidOrUnsafeOrders(t *testing.T) {
	for _, fault := range []string{"thermal", "stop", "pose", "scan", "obstacle", "floor", "height", "recovery", "route", "long", "turn"} {
		t.Run(fault, func(t *testing.T) {
			r, f := readySiteRobot()
			r.manualGuard = func() error { return nil }
			q := Command{Action: "forward", DistanceMeters: .25}
			switch fault {
			case "thermal":
				r.manualGuard = func() error { return errors.New("high temperature") }
			case "stop":
				r.stopUnconfirmed = true
			case "pose":
				r.observed.Pose.Captured = time.Now().Add(-time.Second)
			case "scan":
				r.observed.CloudAt = time.Now().Add(-time.Second)
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 9}] = true
			case "floor":
				delete(r.observed.Grid.Floor, sitenav.Cell{X: 9})
			case "height":
				r.observed.FloorFault = "no floor measurement"
				if r.Status().MeasurementsReady {
					t.Fatal("offered movement without a floor measurement")
				}
			case "recovery":
				q.LocalizeOnFloorGap = true
			case "route":
				q = Command{Action: "navigate", Frame: r.frame, X: .25}
			case "long":
				q.DistanceMeters = 1
			case "turn":
				q = Command{Action: "turn", Degrees: 90}
			}
			result := r.ExecuteCommand(t.Context(), q)
			if result.State != "rejected" || result.BeginFloorGapLocalization != nil || len(f.commands) != 0 {
				t.Fatal(result.State, result.Message, f.commands)
			}
		})
	}
}

func TestManualControllerStopsForNewThermalFault(t *testing.T) {
	r, f := readySiteRobot()
	r.frame = ""
	r.heartbeat = time.Now().Add(-time.Minute)
	r.observed.AllowArrivalTime = true
	r.observed.UsingArrivalTime = true
	r.manualGuard = func() error { return nil }
	if !r.Status().MeasurementsReady || len(f.commands) != 0 {
		t.Fatal("manual status did not remain passive")
	}
	done, _ := startWalkCommand(t, r, "forward", .25)
	r.mu.Lock()
	r.stepLocked(time.Now())
	r.manualGuard = func() error { return errors.New("thermal sensor offline") }
	r.stepLocked(time.Now())
	r.mu.Unlock()
	got := <-done
	if got.State != "failed" || got.Snapshot.Moving || got.Message != "thermal sensor offline" ||
		len(f.commands) != 2 || f.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || f.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal(got.State, got.Message, f.commands)
	}
}
