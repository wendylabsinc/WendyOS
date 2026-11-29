package twinrobot

import (
	"errors"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Two parallel furniture faces leave room to translate broadside, but the
// chassis corners would hit them during a turn. Rotate the whole fixture so
// neither the planner nor the odometry watchdog can rely on a world axis.
func sideCorridor(yaw float64, side int) (*SiteRobot, *robotCommands) {
	r, commands := readySiteRobot()
	r.observed.Pose.Yaw = yaw
	s, c := math.Sincos(yaw)
	for cell := range r.observed.Grid.Floor {
		x, y := (float64(cell.X)+.5)*sitenav.CellSize, (float64(cell.Y)+.5)*sitenav.CellSize
		front, left := c*x+s*y, -s*x+c*y
		if math.Abs(front) > .5 || left*float64(side) < -.4 {
			r.observed.Grid.Obstacles[cell] = true
		}
	}
	return r, commands
}

func TestDiscoverySidestepsWithFixedHeading(t *testing.T) {
	for _, yaw := range []float64{0, math.Pi / 2} {
		for _, side := range []int{1, -1} {
			r, commands := sideCorridor(yaw, side)
			r.frame = ""
			if err := r.DiscoveryStep(1, 1); err != nil {
				t.Fatal(err)
			}
			m := r.discoveryMove
			if m.sidestep != side || m.turning {
				t.Fatalf("expected side %d at heading %.2f, got %+v", side, yaw, m)
			}
			now := time.Now()
			for i := 0; i < 20 && r.moving; i++ {
				p := &r.observed.Pose
				p.Received, p.Captured, r.heartbeat, r.observed.CloudAt = now, now, now, now
				r.stepLocked(now)
				cmd := commands.commands[len(commands.commands)-1]
				if !r.moving {
					if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || r.discoveryState != 2 {
						t.Fatalf("failed to reach side view: %s", r.message)
					}
					break
				}
				if cmd.Forward != 0 || cmd.Yaw != 0 || cmd.Lateral != float64(side)*discoveryLateralSpeed {
					t.Fatalf("wrong lateral command: %+v", cmd)
				}
				p.Position.X -= .1 * math.Sin(yaw) * cmd.Lateral
				p.Position.Y += .1 * math.Cos(yaw) * cmd.Lateral
				now = now.Add(100 * time.Millisecond)
			}
			if r.moving || r.observed.Pose.Position.Distance(m.target) > .025 || r.frame != "" {
				t.Fatalf("wrong completion: %s", r.message)
			}
		}
	}
}

func TestDiscoverySidestepStopsOnNewEvidence(t *testing.T) {
	for _, fault := range []string{"obstacle", "floor", "yaw", "drift", "lease"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := sideCorridor(0, 1)
			if err := r.DiscoveryStep(1, 1); err != nil {
				t.Fatal(err)
			}
			if r.discoveryMove.sidestep != 1 {
				t.Fatal("expected sidestep")
			}
			now := time.Now()
			r.stepLocked(now)
			// The front corner near the far side of the stopping sweep.
			cell := sitenav.Cell{X: 4, Y: 8}
			switch fault {
			case "obstacle":
				r.observed.Grid.Obstacles[cell] = true
			case "floor":
				delete(r.observed.Grid.Floor, cell)
			case "yaw":
				r.observed.Pose.Yaw = .11
			case "drift":
				r.observed.Pose.Position.X = .07
			case "lease":
				r.heartbeat = now.Add(-time.Second)
			}
			r.stepLocked(now)
			if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("continued after %s: %s", fault, r.message)
			}
		})
	}
	r, commands := sideCorridor(0, 1)
	delete(r.observed.Grid.Floor, sitenav.Cell{X: 4, Y: 7})
	if err := r.DiscoveryStep(1, 1); !errors.Is(err, ErrDiscoveryBlocked) || len(commands.commands) != 0 {
		t.Fatalf("accepted unobserved side corridor: %v", err)
	}
}

func TestDiscoverySidestepsAwayFromClutterBeforeTurning(t *testing.T) {
	r, commands := readySiteRobot()
	// Front furniture blocks walking straight, and the left side is occupied.
	// There is space to turn in place, but the right sidestep preserves the view.
	r.observed.Grid.Obstacles[sitenav.Cell{X: 7, Y: 1}] = true
	r.observed.Grid.Obstacles[sitenav.Cell{X: 0, Y: 5}] = true
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	if r.discoveryMove.sidestep != -1 || r.discoveryMove.turning || len(commands.commands) != 0 {
		t.Fatalf("wrong viewpoint: %+v", r.discoveryMove)
	}
}

func TestSearchSidestepRecoveryUsesFreshClearanceAndAvoidsFailedSide(t *testing.T) {
	r, commands := readySiteRobot()
	search := r.NewDesktopSearchMotion(100)
	if err := search.DiscoveryStep(101, 100); err != nil || r.discoveryMove.sidestep != 0 {
		t.Fatalf("expected the ordinary straight walk on open floor: %v", err)
	}
	r.stopForReplanLocked()
	if err := search.RecoverySidestep(102, 100); err != nil || r.discoveryMove.sidestep != 1 {
		t.Fatalf("expected a lateral recovery on open floor: %v", err)
	}
	r.stopForReplanLocked()
	// Both sides would pass clearance. A stopped lateral leg can only
	// recover in the opposite direction from this stance.
	if err := search.RecoverySidestep(103, 100); err != nil || r.discoveryMove.sidestep != -1 {
		t.Fatalf("retried the stopped side: %v", err)
	}
	r.stepLocked(time.Now())
	cmd := commands.commands[len(commands.commands)-1]
	if cmd.Lateral != -discoveryLateralSpeed || cmd.Yaw != 0 || cmd.Forward != 0 {
		t.Fatalf("unexpected recovery command: %v", cmd)
	}
}

func TestSearchSidestepRecoveryRejectsBothSidesWithClearForwardPath(t *testing.T) {
	r, commands := readySiteRobot()
	search := r.NewDesktopSearchMotion(100)
	r.observed.Grid.Obstacles[sitenav.Cell{X: 0, Y: 6}] = true
	delete(r.observed.Grid.Floor, sitenav.Cell{X: 0, Y: -6})
	err := search.RecoverySidestep(101, 100)
	if !errors.Is(err, ErrDiscoveryBlocked) || !strings.Contains(err.Error(), "left") || !strings.Contains(err.Error(), "right") || r.moving || len(commands.commands) != 0 || r.discoveryHistory.starts != 0 {
		t.Fatalf("blocked side check: %v, starts: %d, commands: %v", err, r.discoveryHistory.starts, commands.commands)
	}
	if err := search.DiscoveryStep(102, 100); err != nil || r.discoveryMove.sidestep != 0 || r.discoveryMove.turning {
		t.Fatalf("expected a clear straight route: %v", err)
	}
}

func TestDiscoverySidestepsTowardMeasuredFloorWhenOtherSideIsUnknown(t *testing.T) {
	r, _ := readySiteRobot()
	r.observed.Grid.Obstacles[sitenav.Cell{X: 7, Y: 1}] = true
	delete(r.observed.Grid.Floor, sitenav.Cell{X: 0, Y: 5})
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	if r.discoveryMove.sidestep != -1 || r.discoveryMove.turning {
		t.Fatalf("expected a right sidestep: %+v", r.discoveryMove)
	}
}

func TestSidestepUsesSettledViewAfterCrossTrackDrift(t *testing.T) {
	for _, scenario := range []string{"reported stop", "short step", "continued drift", "unconfirmed stop", "stale scan", "yaw and drift exceed margin", "no fresh pose"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, commands := sideCorridor(0, 1)
				if err := r.DiscoveryStep(1, 1); err != nil {
					t.Fatal(err)
				}
				tick := func() {
					time.Sleep(100 * time.Millisecond)
					now := time.Now()
					r.heartbeat, r.observed.CloudAt = now, now
					r.observed.Pose.Received, r.observed.Pose.Captured = now, now
					r.stepLocked(now)
				}
				tick()
				r.observed.Pose.Position.Y = .10
				tick()
				r.observed.Pose.Position = sitenav.Point{X: .067, Y: .368}
				switch scenario {
				case "short step":
					r.observed.Pose.Position.Y = .17
				case "unconfirmed stop":
					commands.stopError = errors.New("stop lost")
				case "yaw and drift exceed margin":
					r.observed.Pose.Yaw = .095
				}
				tick()
				count := len(commands.commands)
				if commands.commands[count-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || r.Status().MotionRecoveryAllowed || len(r.discoveryHistory.visited) != 1 {
					t.Fatalf("expected immediate stop without viewpoint credit: %s", r.message)
				}
				waiting := scenario != "unconfirmed stop" && scenario != "yaw and drift exceed margin"
				if r.moving != waiting {
					t.Fatalf("unexpected settling state: %s", r.message)
				}
				if scenario == "continued drift" {
					r.observed.Pose.Position.X = .104
				}
				stopPose := r.observed.Pose
				for i := 0; r.moving && i < 25; i++ {
					time.Sleep(100 * time.Millisecond)
					now := time.Now()
					r.heartbeat = now
					if scenario != "stale scan" {
						r.observed.CloudAt = now
					}
					if scenario != "no fresh pose" {
						r.observed.Pose.Received, r.observed.Pose.Captured = now, now
					}
					r.stepLocked(now)
					if i == 0 && scenario == "reported stop" && (!r.moving || len(r.discoveryHistory.visited) != 1) {
						t.Fatal("one stationary packet was credited as a new viewpoint")
					}
				}
				for _, cmd := range commands.commands[count:] {
					if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatal("sent another movement while settling", cmd)
					}
				}
				state := r.Status()
				if scenario == "reported stop" {
					if state.DiscoveryState != 2 || state.Moving || len(r.discoveryHistory.visited) != 2 || r.discoveryHistory.visited[1] != stopPose.Position {
						t.Fatalf("lost the measured viewpoint: %+v, %s", r.discoveryHistory.visited, state.Message)
					}
				} else if state.Moving || state.DiscoveryState != 3 || state.MotionRecoveryAllowed != (scenario == "short step") || len(r.discoveryHistory.visited) != 1 {
					t.Fatalf("unexpected recovery: %+v, %s", r.discoveryHistory.visited, state.Message)
				}
			})
		})
	}
}
