package twinrobot

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestLookTurnWithoutSiteAlignmentAndAcrossYawWrap(t *testing.T) {
	for _, direction := range []int{-1, 1} {
		r, f := readySiteRobot()
		r.frame = ""
		r.observed.Pose.Yaw = float64(direction) * 3.05
		if err := r.Look(1, direction); err != nil {
			t.Fatal(err)
		}
		if len(f.commands) != 0 {
			t.Fatal("look start bypassed motion watchdog")
		}
		r.stepLocked(time.Now())
		if len(f.commands) != 1 || f.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || f.commands[0].Forward != 0 || f.commands[0].Lateral != 0 || f.commands[0].Yaw*float64(direction) <= 0 || math.Abs(f.commands[0].Yaw) != searchTurnSpeed {
			t.Fatal("incorrect turn command", f.commands)
		}
		// A paired turn passes the former 30-degree stop, even across +/-pi.
		r.observed.Pose.Yaw = math.Remainder(r.observed.Pose.Yaw+float64(direction)*math.Pi/6, 2*math.Pi)
		r.stepLocked(time.Now())
		if !r.moving || r.lookState != 1 || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
			t.Fatal("paired turn stopped at 30 degrees")
		}
		r.observed.Pose.Yaw = math.Remainder(r.observed.Pose.Yaw+float64(direction)*math.Pi/6, 2*math.Pi)
		r.stepLocked(time.Now())
		if r.moving || r.lookState != 2 || r.lookTurn != nil || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatal("turn did not stop at target")
		}
		r.Stop(2)
		if err := r.Look(1, direction); err == nil {
			t.Fatal("stale order restarted turn")
		}
	}
}

func TestLookTurnRejectsBlockedSweepAndUnknownFloor(t *testing.T) {
	r, f := readySiteRobot()
	// Find a cell outside the starting footprint that is inside the turn sweep.
	var blocked sitenav.Cell
	found := false
	for x := -8; x <= 8 && !found; x++ {
		for y := -8; y <= 8; y++ {
			cell := sitenav.Cell{X: x, Y: y}
			r.observed.Grid.Obstacles[cell] = true
			if r.observed.Grid.ClearPose(sitenav.Point{}, 0) && !r.observed.Grid.Turn(sitenav.Point{}, 0, lookAngle+lookStopMargin) {
				blocked = cell
				found = true
				break
			}
			delete(r.observed.Grid.Obstacles, cell)
		}
	}
	if !found {
		t.Fatal("missing swept corner fixture")
	}
	if err := r.Look(1, 1); err == nil || r.moving || len(f.commands) != 0 {
		t.Fatal("accepted obstacle in swept corner")
	}
	delete(r.observed.Grid.Obstacles, blocked)
	delete(r.observed.Grid.Floor, blocked)
	r.underBodyAllowance = true
	if err := r.Look(2, 1); err == nil || r.moving {
		t.Fatal("departure allowance expanded to unseen turning floor")
	}
}

func TestLookTurnStopsOnFaults(t *testing.T) {
	for _, fault := range []string{"stale-pose", "stale-cloud", "lease", "drift", "wrong-way", "obstacle", "unknown-floor", "no-progress", "timeout", "closed", "stop-failed"} {
		t.Run(fault, func(t *testing.T) {
			r, f := readySiteRobot()
			if err := r.Look(1, 1); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			switch fault {
			case "stale-pose":
				r.observed.Pose.Received = now.Add(-time.Second)
			case "stale-cloud":
				r.observed.CloudAt = now.Add(-time.Second)
			case "lease":
				r.heartbeat = now.Add(-time.Second)
			case "drift":
				r.observed.Pose.Position.X = .09
			case "wrong-way":
				r.observed.Pose.Yaw = -.1
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{}] = true
			case "unknown-floor":
				delete(r.observed.Grid.Floor, sitenav.Cell{})
			case "no-progress":
				r.lookTurn.progressAt = now.Add(-3 * time.Second)
			case "timeout":
				r.started = now.Add(-9 * time.Second)
			case "closed":
				r.closed = true
			case "stop-failed":
				f.stopError = errLookTest{}
				r.closed = true
			}
			r.stepLocked(now)
			if r.moving || r.lookState != 3 || r.lookTurn != nil || len(f.commands) != 1 || f.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal("fault did not stop turn", f.commands)
			}
			if fault == "stop-failed" && !r.stopUnconfirmed {
				t.Fatal("unacknowledged stop lost")
			}
		})
	}
}

type errLookTest struct{}

func (errLookTest) Error() string { return "stop failed" }

func TestLookTurnRequiresFreshObservationsAndValidDirection(t *testing.T) {
	for _, kind := range []string{"direction", "pose", "cloud", "lease"} {
		r, f := readySiteRobot()
		direction := 1
		switch kind {
		case "direction":
			direction = 2
		case "pose":
			r.observed.Pose.Captured = time.Time{}
		case "cloud":
			r.observed.CloudAt = time.Time{}
		case "lease":
			r.heartbeat = time.Time{}
		}
		if err := r.Look(1, direction); err == nil || r.moving || len(f.commands) != 0 {
			t.Fatal("unsafe start", kind)
		}
	}
}

// Simulate an SDK that rejects the old 0.5 rad/s rate, including near the
// target. Transport success alone cannot prove physical actuation.
func TestLookTurnDoesNotTaperIntoLowYawRates(t *testing.T) {
	for _, direction := range []int{-1, 1} {
		r, f := readySiteRobot()
		f.minYaw = .6
		if err := r.Look(1, direction); err != nil {
			t.Fatal(err)
		}
		for _, remaining := range []float64{.4, .2, .1, .04} {
			r.observed.Pose.Yaw = float64(direction) * (lookAngle - remaining)
			r.stepLocked(time.Now())
			command := f.commands[len(f.commands)-1]
			if command.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || math.Abs(command.Yaw) < f.minYaw || command.Yaw*float64(direction) <= 0 {
				t.Fatal("sub-threshold turn", command)
			}
		}
		r.observed.Pose.Yaw = float64(direction) * lookAngle
		r.stepLocked(time.Now())
		if r.moving || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatal("expected acknowledged stop, not sub-threshold velocity")
		}
	}
	if lookStopMargin < lookSpeed*.5+lookSpeed*lookSpeed/2 {
		t.Fatal("turning clearance does not cover command lease and braking")
	}
}

func TestAutomaticLookChoosesClearSide(t *testing.T) {
	r, f := readySiteRobot()
	p := &r.observed.Pose
	p.Position = sitenav.Point{X: .03, Y: .02}
	found := false
	sweep := lookAngle + turnClearanceAngle(searchTurnSpeed)
	for _, yaw := range []float64{0, .15, .30, .45, .60} {
		p.Yaw = yaw
		for x := -6; x <= 6 && !found; x++ {
			for y := -6; y <= 6; y++ {
				cell := sitenav.Cell{X: x, Y: y}
				g := r.observed.Grid
				g.Obstacles[cell] = true
				if !g.Turn(p.Position, yaw, yaw+sweep) && g.Turn(p.Position, yaw, yaw-sweep) {
					found = true
					break
				}
				delete(g.Obstacles, cell)
			}
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatal("missing one-sided clearance fixture")
	}
	if err := r.Look(1, 0); err != nil {
		t.Fatal(err)
	}
	if r.lookTurn.direction != -1 || len(f.commands) != 0 {
		t.Fatal("automatic look did not choose clear right turn")
	}
	r.stepLocked(time.Now())
	if len(f.commands) != 1 || f.commands[0].Yaw != -searchTurnSpeed {
		t.Fatal("wrong automatic turn rate")
	}
}

func TestSupervisedLookAllowsUnknownFloorDuringTurn(t *testing.T) {
	r, f := readySiteRobot()
	r.allowUnobservedFloor = true
	r.observed.Grid.Floor = nil
	if err := r.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if !r.moving || len(f.commands) != 1 || f.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
		t.Fatal("unknown floor stopped supervised turn")
	}
	r.observed.Grid.Obstacles[sitenav.Cell{}] = true
	r.stepLocked(time.Now())
	if r.moving || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("observed blocker failed to stop turn")
	}
}

func TestLookTurnFasterRateReachesBoundedTarget(t *testing.T) {
	for _, direction := range []int{-1, 1} {
		r, f := readySiteRobot()
		f.minYaw = .6
		if err := r.Look(1, direction); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for i := 0; i < 20 && r.moving; i++ {
			now = now.Add(100 * time.Millisecond)
			r.heartbeat = now
			r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
			r.stepLocked(now)
			command := f.commands[len(f.commands)-1]
			if command.Command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
				if command.Forward != 0 || command.Lateral != 0 || math.Abs(command.Yaw) > 1 {
					t.Fatal("unbounded look turn", command)
				}
				r.observed.Pose.Yaw += command.Yaw * .1
			}
		}
		if r.moving || r.lookState != 2 || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatal("faster look did not finish with a stop", r.message)
		}
		if overshoot := math.Abs(r.observed.Pose.Yaw) - lookAngle; overshoot < -.025 || overshoot > searchTurnSpeed*.1 {
			t.Fatal("turn exceeded target by more than one controller tick", overshoot)
		}
	}
}

func TestDelayedControlTickUsesCurrentTimeForFreshOdometry(t *testing.T) {
	r, f := readySiteRobot()
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.done = make(chan struct{})
	defer func() { r.cancel(); <-r.done }()
	if err := r.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	go r.run()
	// Simulate scan processing holding the lock across queued control ticks.
	time.Sleep(300 * time.Millisecond)
	now := time.Now()
	r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
	r.heartbeat, r.lastPosePacket = now, now
	r.mu.Unlock()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		count := len(f.commands)
		moving, message := r.moving, r.message
		r.mu.Unlock()
		if count > 0 {
			if !moving {
				t.Fatalf("fresh odometry rejected after delayed tick: %s", message)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no control tick")
}
