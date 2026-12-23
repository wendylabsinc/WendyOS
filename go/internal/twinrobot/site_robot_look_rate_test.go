package twinrobot

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func lookRateRobot(t *testing.T, speed float64) (*SiteRobot, *robotCommands) {
	t.Helper()
	r, commands := trackingRobot()
	r.observationProfile.TurnSpeed = speed
	r.observed.Grid = measuredTrackingGrid(t)
	return r, commands
}

func TestProfileLookPlansAtDispatchedRate(t *testing.T) {
	for _, speed := range []float64{.8, .4} {
		for _, automatic := range []bool{false, true} {
			r, commands := lookRateRobot(t, speed)
			p := &r.observed.Pose
			hazard := sitenav.Cell{X: -5, Y: -4}
			if speed == .8 {
				// With the square G1 body both complete sweeps span a footprint
				// period. Their discretization padding still differs at this edge.
				p.Position = sitenav.Point{X: .013, Y: .0065}
				p.Yaw = 5 * math.Pi / 180
				hazard = sitenav.Cell{X: -5, Y: 3}
			}
			r.observed.Grid.Obstacles[hazard] = true
			if clearLookDirection(r.observed.Grid, *p, 1, lookAngle, speed) != 1 || clearLookDirection(r.observed.Grid, *p, 1, lookAngle, searchTurnSpeed) != 0 {
				t.Fatal("fixture must distinguish actual-rate clearance from the previous 1 rad/s sweep")
			}
			var err error
			if automatic {
				motion := &localizationMotion{robot: r, epoch: r.poseEpoch}
				err = r.startLookLocked(1, lookAngle, searchTurnSpeed, motion, false)
			} else {
				err = r.Look(1, 1)
			}
			if err != nil || r.lookTurn == nil || r.lookTurn.speed != speed || math.Abs(r.lookTurn.targetYaw-p.Yaw-lookAngle) > 1e-12 {
				t.Fatalf("profile%v automatic%v planned a different rate/angle: %v %+v", speed, automatic, err, r.lookTurn)
			}
			r.stepLocked(time.Now())
			if len(commands.commands) != 1 || commands.commands[0].Yaw != speed {
				t.Fatal("first live check did not dispatch the planned rate", commands.commands)
			}
			// The same live check must still stop when the footprint becomes unsafe.
			r.observed.Grid.Obstacles[sitenav.Cell{}] = true
			r.stepLocked(time.Now())
			if r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal("matching the rate weakened the live obstacle guard")
			}
		}
	}
}

func TestProfileLookStillRejectsUnsafeFootprint(t *testing.T) {
	for _, speed := range []float64{.8, .4} {
		for _, occupied := range []bool{false, true} {
			r, commands := lookRateRobot(t, speed)
			if occupied {
				r.observed.Grid.Obstacles[sitenav.Cell{}] = true
			} else {
				delete(r.observed.Grid.Floor, sitenav.Cell{})
			}
			motion := &localizationMotion{robot: r, epoch: r.poseEpoch}
			if err := r.startLookLocked(0, lookAngle, searchTurnSpeed, motion, true); !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
				t.Fatalf("unsafe footprint admitted at%v: %v", speed, err)
			}
		}
	}
}

func TestProfileLookSingleLeaseUsesSameRateAndDoesNotRenew(t *testing.T) {
	for _, speed := range []float64{.8, .4} {
		r, commands := lookRateRobot(t, speed)
		hazard := sitenav.Cell{X: -6, Y: -1}
		if speed == .4 {
			hazard.X = -5
		}
		r.observed.Grid.Obstacles[hazard] = true
		p := r.observed.Pose
		if side, _ := fitSearchLook(r.observed.Grid, p, 1, speed); side != 0 || clearLookDirection(r.observed.Grid, p, 1, 0, speed) != 1 || clearLookDirection(r.observed.Grid, p, 1, 0, searchTurnSpeed) != 0 {
			t.Fatal("fixture must fit only the actual-rate single-lease stopping sweep")
		}
		motion := &localizationMotion{robot: r, epoch: r.poseEpoch}
		if err := r.startLookLocked(1, lookAngle, searchTurnSpeed, motion, true); err != nil {
			t.Fatal(err)
		}
		if !r.lookTurn.singleLease || r.lookTurn.speed != speed {
			t.Fatal("single-lease fallback replaced the checked profile rate")
		}
		r.stepLocked(time.Now())
		if len(commands.commands) != 1 || commands.commands[0].Yaw != speed || r.lookTurn.acknowledgedAt.IsZero() {
			t.Fatal("single-lease command did not use the checked rate")
		}
		r.stepLookLocked(time.Now().Add(50 * time.Millisecond))
		if len(commands.commands) != 1 {
			t.Fatal("single-lease turn renewed its command")
		}
		r.Stop(2)
		if r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatal("operator Stop did not revoke the single lease")
		}
	}
}

func TestProfileBacktrackRoomMatchesPartialLook(t *testing.T) {
	for _, speed := range []float64{.8, .4} {
		r, _ := lookRateRobot(t, speed)
		hazard := sitenav.Cell{X: -5, Y: -3}
		if speed == .4 {
			hazard = sitenav.Cell{X: -6, Y: -1}
		}
		r.observed.Grid.Obstacles[hazard] = true
		p := r.observed.Pose
		if !backtrackTurnRoom(r.observed.Grid, p.Position, p.Yaw, r.effectiveLookSpeed(searchTurnSpeed)) || backtrackTurnRoom(r.observed.Grid, p.Position, p.Yaw, searchTurnSpeed) {
			t.Fatal("retreat endpoint must fit the actual profile turn but reject the larger old sweep")
		}
		motion := &localizationMotion{robot: r, epoch: r.poseEpoch}
		if err := r.startLookLocked(0, lookAngle, searchTurnSpeed, motion, false); err != nil || r.lookTurn == nil || r.lookTurn.speed != speed {
			t.Fatalf("retreat endpoint disagreed with the resulting look: %v", err)
		}
		if angle := math.Abs(r.lookTurn.targetYaw - p.Yaw); angle < minSearchLookDegrees*math.Pi/180-1e-12 || angle >= lookAngle {
			t.Fatal("fixture must require an ordinary partial look", angle)
		}
	}
}

func TestProfileLookReadinessUsesConfiguredStoppingSweep(t *testing.T) {
	r, commands := lookRateRobot(t, .4)
	r.observed.Grid.Obstacles[sitenav.Cell{X: -5, Y: -4}] = true
	p := r.observed.Pose
	if clearLookDirection(r.observed.Grid, p, 0, lookAngle, lookSpeed) != 0 || clearLookDirection(r.observed.Grid, p, 0, lookAngle, .4) == 0 {
		t.Fatal("fixture must distinguish the fixed .8 stopping margin from this profile")
	}
	heartbeat, sequence := r.heartbeat, r.commandSequence
	result := r.SearchReadiness()
	if !result.Turn || result.FullScan || len(commands.commands) != 0 || r.moving || r.heartbeat != heartbeat || r.commandSequence != sequence {
		t.Fatalf("incorrect profile readiness or authority mutation: %+v", result)
	}
	if err := r.Look(1, result.TurnDirection); err != nil {
		t.Fatal("readiness and ordinary Look disagree", err)
	}
}
