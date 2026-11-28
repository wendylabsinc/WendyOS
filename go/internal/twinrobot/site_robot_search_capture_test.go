package twinrobot

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestSearchUsesStartingGroundBesideGo2(t *testing.T) {
	for _, action := range []string{"turn", "viewpoint"} {
		t.Run(action, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.underBodyAllowance, r.allowUnobservedFloor = true, true
			// Cell (0, 2) is centered 6 cm ahead and 27 cm left of this pose.
			r.observed.Pose.Position = sitenav.Point{X: -.01, Y: -.02}
			gap := sitenav.Cell{X: 0, Y: 2}
			delete(r.observed.Grid.Floor, gap)
			owner, err := r.BeginLocalizationSearch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if action == "turn" {
				err = owner.Look(1, 1)
			} else {
				err = owner.DiscoveryStep(1)
			}
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			r.stepLocked(now)
			if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || r.observed.Grid.Floor[gap] {
				t.Fatalf("expected movement with the raw floor gap preserved: %v", commands.commands)
			}
			r.observed.Grid.Obstacles[gap] = true
			r.stepLocked(now.Add(100 * time.Millisecond))
			if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("expected Stop for a hazard in the starting ground: %v", commands.commands)
			}
		})
	}
}

// The same 17 unobserved cells persisted across the two stationary Go2 captures.
func removeCapturedBlindPatch(r *SiteRobot) {
	for _, c := range []sitenav.Cell{
		{X: -3, Y: -1}, {X: -3}, {X: -3, Y: 1},
		{X: -2, Y: -2}, {X: -2, Y: -1}, {X: -2}, {X: -2, Y: 1},
		{X: -1, Y: -2}, {X: -1, Y: -1}, {X: -1}, {X: -1, Y: 1}, {X: -1, Y: 2},
		{Y: -2}, {Y: -1}, {Y: 1}, {X: 1, Y: -1}, {X: 1, Y: 1},
	} {
		delete(r.observed.Grid.Floor, c)
	}
}

func TestSearchFitsLookBesideCapturedBlindSpot(t *testing.T) {
	for _, direction := range []int{0, -1} {
		name := "automatic"
		if direction < 0 {
			name = "right only"
		}
		t.Run(name, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.underBodyAllowance = true // measured-floor policy
			// Retain only the blind patch beside the base and the pose's
			// offset within the 10 cm grid from a stationary hardware capture.
			// Of these cells, only (-3, 1) extends past the starting footprint.
			p := &r.observed.Pose
			p.Position = sitenav.Point{X: -.027526, Y: .011203}
			p.Yaw = 30.4 * math.Pi / 180
			removeCapturedBlindPatch(r)
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if err := owner.DiscoveryStep(1); !errors.Is(err, ErrDiscoveryBlocked) || len(commands.commands) != 0 {
				t.Fatalf("walking across the blind patch: err=%v, commands=%v", err, commands.commands)
			}
			err = owner.Look(2, direction)
			if direction < 0 {
				if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
					t.Fatalf("right turn lacks stopping room: err=%v, commands=%v", err, commands.commands)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// 62.8 degrees clear to the left less the 44.1 degree stopping
			// allowance at 0.8 rad/s leaves an 18 degree whole-degree target.
			target := r.lookTurn.targetYaw
			if angle := (target - p.Yaw) * 180 / math.Pi; math.Abs(angle-18) > .01 {
				t.Fatalf("planned %.2f degree turn, want 18", angle)
			}
			r.stepLocked(time.Now())
			if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE ||
				commands.commands[0].Yaw != .8 || commands.commands[0].Forward != 0 || commands.commands[0].Lateral != 0 {
				t.Fatalf("expected a left turn in place, got %v", commands.commands)
			}
			// Check the same scan from intermediate headings as the watchdog
			// does before sending each subsequent MOVE.
			start := p.Yaw
			for _, fraction := range []float64{.25, .50, .75} {
				p.Yaw = start + fraction*(target-start)
				r.stepLocked(time.Now())
				cmd := commands.commands[len(commands.commands)-1]
				if !r.moving || cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Yaw != .8 {
					t.Fatalf("lost clearance at %.0f%%: %v", 100*fraction, cmd)
				}
			}
			p.Yaw = target
			r.stepLocked(time.Now())
			if r.moving || r.lookState != 2 || len(commands.commands) != 5 || commands.commands[4].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("expected stop at measured heading, got %v", commands.commands)
			}
		})
	}
}

func TestSearchStopsWhenCapturedBlindSpotEntersBrakingSweep(t *testing.T) {
	r, commands := readySiteRobot()
	r.underBodyAllowance = true // measured-floor policy
	removeCapturedBlindPatch(r)
	p := r.observed.Pose
	p.Position = sitenav.Point{X: -.026227, Y: .01122}
	p.Yaw = 21.1 * math.Pi / 180
	r.observed.Pose = p
	grid := r.observed.Grid.WithDeparture(r.departureLocked(time.Now()))
	// A short right turn by itself fits. Even a single velocity command
	// needs the additional lease and braking room beyond the starting yaw.
	if !grid.Turn(p.Position, p.Yaw, p.Yaw-30*math.Pi/180) {
		t.Fatal("capture lost its clear 30-degree right sweep")
	}
	for _, side := range []float64{-1, 1} {
		if grid.Turn(p.Position, p.Yaw, p.Yaw+side*turnClearanceAngle(lookSpeed)) {
			t.Fatalf("unexpected stopping room for direction %g", side)
		}
	}

	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.DiscoveryStep(1); !errors.Is(err, ErrDiscoveryBlocked) {
		t.Fatalf("walk into the unobserved lateral drift margin: %v", err)
	}
	if err := owner.Look(2, 0); !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
		t.Fatalf("turn beyond stopping clearance: err=%v, commands=%v", err, commands.commands)
	}
}

// Replay the stationary body-center gap reported by andreas-dog. The cloud is
// cropped to 1.6 m around the measured pose, retaining its original voxel grid.
func TestGo2SearchTurnOverCenterLowerReturn(t *testing.T) {
	r, commands := readySiteRobot()
	r.underBodyAllowance, r.allowUnobservedFloor = true, true
	now := time.Now()
	replayStandingScan(t, r, now, 1795896644741056865, "go2-center-lower-return.bin",
		`"position":[-0.465697,-0.839642,0.312241],"imu_state":{"quaternion":[-0.762777,0.020353,-0.013834,0.646193]}`,
		`"foot_force":[98,112,93,100],"motor_state":[{"q":0.238383},{"q":0.6683},{"q":-1.535648},{"q":-0.061002},{"q":0.895866},{"q":-1.568917},{"q":0.004938},{"q":0.693152},{"q":-1.404059},{"q":0.023599},{"q":0.802061},{"q":-1.484719}]`)
	center := sitenav.Cell{X: -5, Y: -9}
	if r.observed.Grid.Floor[center] || r.observed.Grid.Obstacles[center] {
		t.Fatal("capture no longer reproduces the unknown cell beneath the body")
	}
	owner, err := r.BeginLocalizationSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Look(1, 0); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(now)
	if len(commands.commands) != 1 || commands.commands[0].Yaw == 0 || commands.commands[0].Forward != 0 {
		t.Fatalf("expected a search turn: %v", commands.commands)
	}
	r.observed.Grid.Obstacles[center] = true
	r.stepLocked(now.Add(100 * time.Millisecond))
	if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("new hazard failed to stop the turn")
	}
}
