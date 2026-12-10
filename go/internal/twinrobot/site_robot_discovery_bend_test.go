package twinrobot

import (
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func discoveryBendFixture(t *testing.T, wallX int) (*SiteRobot, *robotCommands) {
	t.Helper()
	r, commands := robotAtDiscoveryBend(wallX)
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	if r.discoveryMove.nextView == nil {
		t.Fatalf("expected an intermediate waypoint, got %+v", r.discoveryMove)
	}
	return r, commands
}

func robotAtDiscoveryBend(wallX int) (*SiteRobot, *robotCommands) {
	r, commands := readySiteRobot()
	r.frame = ""
	// The back of Go2 starts between two obstacles. A wall ahead leaves
	// room to step out and turn, but cuts off every direct viewpoint.
	grid := r.observed.Grid
	grid.Obstacles[sitenav.Cell{X: wallX - 19, Y: 3}] = true
	grid.Obstacles[sitenav.Cell{X: wallX - 19, Y: -4}] = true
	for y := -20; y < 20; y++ {
		grid.Obstacles[sitenav.Cell{X: wallX, Y: y}] = true
	}
	return r, commands
}

func TestDiscoveryWalksToViewpointAroundBend(t *testing.T) {
	r, commands := discoveryBendFixture(t, 15)
	move := r.discoveryMove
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

func TestDiscoveryRechecksBendBeforeTurning(t *testing.T) {
	for _, fault := range []string{"occupied", "missing floor", "pre-stop scan", "operator stop"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := discoveryBendFixture(t, 15)
			now := time.Now()
			move := r.discoveryMove
			p := &r.observed.Pose
			p.Position = move.target
			r.stepLocked(now)
			if !move.waitingAtBend || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal("expected acknowledged stop at bend")
			}
			// Put the fault beyond the turn footprint, on the second leg.
			yaw := sitenav.Heading(move.target, *move.nextView)
			cell := sitenav.Cell{X: int(math.Floor((p.Position.X + .9*math.Cos(yaw)) / sitenav.CellSize)), Y: int(math.Floor((p.Position.Y + .9*math.Sin(yaw)) / sitenav.CellSize))}
			switch fault {
			case "occupied":
				r.observed.Grid.Obstacles[cell] = true
			case "missing floor":
				delete(r.observed.Grid.Floor, cell)
			case "operator stop":
				r.Stop(2)
			}
			for tick := 1; tick <= 30 && r.moving; tick++ {
				at := move.turnStopAt.Add(time.Duration(tick) * 100 * time.Millisecond)
				r.heartbeat, p.Received, p.Captured = at, at, at
				if fault != "pre-stop scan" {
					r.observed.CloudAt = at
				}
				r.stepLocked(at)
			}
			if r.moving || r.discoveryState == 2 || len(r.discoveryHistory.visited) != 1 {
				t.Fatal("unsafe bend marked as reached", r.message)
			}
			for _, cmd := range commands.commands {
				if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("unexpected movement at blocked bend", cmd)
				}
			}
		})
	}
}

// A 10 cm leg at 0.65 m/s can coast past its bend before odometry reports
// arrival. Feed the previous tick's translation and one tick of braking travel.
func TestShortBendBrakesBeforeDelayedOdometryReportsArrival(t *testing.T) {
	r, commands := discoveryBendFixture(t, 14)
	move := r.discoveryMove
	if math.Abs(move.origin.Distance(move.target)-.1) > 1e-6 {
		t.Fatalf("expected 10 cm bend, got %+v", move)
	}
	start := time.Now()
	p := &r.observed.Pose
	position, previous := p.Position, p.Position
	var forwardAtBend int
	wasWalking := false
	for tick := 0; tick < 120 && r.moving; tick++ {
		now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
		p.Position, p.Captured = previous, now.Add(-100*time.Millisecond)
		p.Received, r.heartbeat, r.observed.CloudAt = now, now, now
		previous = position
		r.stepLocked(now)
		cmd := commands.commands[len(commands.commands)-1]
		travel := .1 * cmd.Forward
		if cmd.Command == pb.UnitreeCommand_UNITREE_COMMAND_STOP && wasWalking {
			travel = .065
		}
		wasWalking = cmd.Forward > 0
		if r.discoveryMove == move && wasWalking {
			forwardAtBend++
		}
		position.X += travel * math.Cos(p.Yaw)
		position.Y += travel * math.Sin(p.Yaw)
		p.Yaw += .1 * cmd.Yaw
	}
	if forwardAtBend != 1 || r.moving || r.discoveryState != 2 || r.discoveryHistory.starts != 1 {
		t.Fatalf("issued %d forward commands on the short leg, state=%d: %s", forwardAtBend, r.discoveryState, r.message)
	}
}

// The body advances for one control tick and coasts for one more after Stop.
// Each delivered pose describes where the body was at its capture time.
func TestShortBendWithSensorLatency(t *testing.T) {
	const tick = 100 * time.Millisecond
	const ms = time.Millisecond
	// Each profile gives successive capture-to-delivery delays. Hold the
	// final delay for subsequent packets. A nil profile has no delay.
	type delays []time.Duration
	lagAt := func(profile delays, n int) time.Duration {
		if len(profile) == 0 {
			return 0
		}
		return profile[min(n, len(profile)-1)]
	}
	atLimit := delays{sitenav.MaxAge}
	lateAfterStop := delays{sitenav.MaxAge, sitenav.MaxAge, sitenav.MaxAge + ms}
	for _, tc := range []struct {
		name            string
		odometry, lidar delays
	}{
		{"no delay", nil, nil},
		{"half tick", delays{50 * ms}, delays{50 * ms}},
		{"one tick", delays{tick}, delays{tick}},
		{"odometry behind lidar", delays{250 * ms}, delays{50 * ms}},
		{"lidar behind odometry", delays{50 * ms}, delays{450 * ms}},
		{"jitter during braking", delays{50 * ms, 125 * ms, 200 * ms, 125 * ms, 50 * ms}, delays{200 * ms, 100 * ms, 125 * ms, 200 * ms, 250 * ms, 100 * ms}},
		{"odometry at freshness limit", atLimit, nil},
		{"lidar at freshness limit", nil, atLimit},
		{"odometry becomes stale", lateAfterStop, nil},
		{"lidar becomes stale", nil, lateAfterStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, commands := discoveryBendFixture(t, 14)
			first := r.discoveryMove
			pose := &r.observed.Pose
			// Allow pre-departure captures to arrive during the walk.
			start := time.Now().Add(sitenav.MaxAge)
			var firstStationaryCapture time.Time
			for n := 0; n < 20; n++ {
				now := start.Add(time.Duration(n) * tick)
				poseLag, scanLag := lagAt(tc.odometry, n), lagAt(tc.lidar, n)
				pose.Captured, pose.Received = now.Add(-poseLag), now
				travelTime := min(max(pose.Captured.Sub(start), 0), 2*tick)
				pose.Position.X = first.origin.X + discoverySpeed*travelTime.Seconds()
				r.observed.CloudAt, r.heartbeat = now.Add(-scanLag), now
				if travelTime == 2*tick && firstStationaryCapture.IsZero() {
					firstStationaryCapture = pose.Captured
				}

				r.stepLocked(now)
				if poseLag > sitenav.MaxAge || scanLag > sitenav.MaxAge {
					if r.moving || r.discoveryState != 3 || len(commands.commands) != 3 || commands.commands[2].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatalf("expected a stop on stale input, got %v: %s", commands.commands, r.message)
					}
					return
				}
				if !r.moving {
					t.Fatalf("stopped after %s: %s", now.Sub(start), r.message)
				}
				switch n {
				case 0:
					if len(commands.commands) != 1 || commands.commands[0].Forward != discoverySpeed {
						t.Fatal("expected a single forward command", commands.commands)
					}
				case 1:
					if len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatal("expected Stop on the next tick", commands.commands)
					}
				}
				if n > 1 && len(commands.commands) != 2 {
					t.Fatal("issued another command before settling", commands.commands)
				}
				if r.discoveryMove != first {
					if firstStationaryCapture.IsZero() || pose.Captured.Sub(firstStationaryCapture) < tick || !r.observed.CloudAt.After(first.turnStopAt) {
						t.Fatalf("planned the turn early: odometry %s, lidar %s after Stop", pose.Captured.Sub(first.turnStopAt), r.observed.CloudAt.Sub(first.turnStopAt))
					}
					if !r.discoveryMove.turning || r.discoveryHistory.starts != 1 {
						t.Fatal("expected the second leg of the same viewpoint move")
					}
					return
				}
			}
			t.Fatal("fresh odometry and LiDAR did not release the turn")
		})
	}
}

func TestBendStopsOnNoProgressOrExcessiveCoast(t *testing.T) {
	for _, fault := range []string{"stalled", "overshoot", "lateral drift", "heading drift"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := discoveryBendFixture(t, 14)
			start := time.Now()
			move := r.discoveryMove
			for tick := 0; tick < 35 && r.moving; tick++ {
				at := start.Add(time.Duration(tick) * 100 * time.Millisecond)
				p := &r.observed.Pose
				p.Received, p.Captured, r.heartbeat, r.observed.CloudAt = at, at, at, at
				if move.waitingAtBend {
					switch fault {
					case "overshoot":
						p.Position.X = move.target.X + .11
					case "lateral drift":
						p.Position.Y += .07
					case "heading drift":
						p.Yaw += .11
					}
				}
				r.stepLocked(at)
			}
			for _, cmd := range commands.commands {
				if cmd.Yaw != 0 {
					t.Fatalf("turned at an unconfirmed waypoint: %v", cmd)
				}
			}
			if r.moving || r.discoveryState != 3 || r.motionRecoveryAllowed || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("missing terminal stop after %s: %s", fault, r.message)
			}
		})
	}
}
