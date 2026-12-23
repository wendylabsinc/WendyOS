package twinrobot

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestObjectSearchCameraEvidenceNeedsNoRoomButBindsMotionAndTiming(t *testing.T) {
	for _, fault := range []string{"none", "old", "predemand", "mismatched", "height", "rotation", "moving", "superseded", "canceled", "epoch"} {
		t.Run(fault, func(t *testing.T) {
			r, _ := readySiteRobot()
			r.frame = ""
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			owner, err := r.BeginLocalizationSearch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			now := time.Now()
			r.observed.Pose.Received = now
			r.observed.Pose.Captured = now
			r.observed.CloudAt = now
			received, after := now.UnixNano(), now.Add(-time.Millisecond)
			switch fault {
			case "old":
				received = now.Add(-4 * time.Second).UnixNano()
				after = now.Add(-5 * time.Second)
			case "predemand":
				after = now.Add(time.Second)
			case "mismatched":
				received = now.Add(-time.Second).UnixNano()
				after = now.Add(-2 * time.Second)
			}
			view, err := owner.SearchCameraView(received, after)
			if fault == "old" || fault == "predemand" || fault == "mismatched" {
				if err == nil {
					t.Fatal("accepted invalid capture")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "height":
				r.observed.Pose.Height += .04
			case "rotation":
				r.observed.Pose.Yaw += .04
			case "moving":
				r.moving = true
			case "superseded":
				r.Stop(1)
			case "canceled":
				cancel()
			case "epoch":
				r.poseEpoch++
			}
			_, err = owner.FinishSearchCameraView(view, [4]float64{})
			if fault == "none" {
				if err != nil || r.intentActive || r.frame != "" {
					t.Fatal("map-free evidence could not finish", err)
				}
			} else if err == nil {
				t.Fatal("invalidated evidence completed", fault)
			}
		})
	}
}
func TestObjectSearchRejectsUnknownFloorBeyondDeparture(t *testing.T) {
	for _, action := range []string{"turn", "viewpoint"} {
		t.Run(action, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.frame = ""
			r.allowUnobservedFloor = true
			r.underBodyAllowance = true
			r.observed.Grid.Floor = map[sitenav.Cell]bool{}
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if action == "turn" {
				err = owner.Look(1, 1)
			} else {
				err = owner.DiscoveryStep(1)
			}
			if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 || r.strictMeasuredFloor || !r.allowUnobservedFloor || !r.underBodyAllowance {
				t.Fatal("automatic search leaked manual allowance", err)
			}
			if action == "turn" && !strings.Contains(err.Error(), "unobserved floor") {
				t.Fatal("misreported unknown floor as obstacle", err)
			}
		})
	}
}

func TestObjectSearchUsesFixedDepartureAllowance(t *testing.T) {
	for _, action := range []string{"turn", "viewpoint"} {
		for _, fault := range []string{"none", "disabled", "obstacle", "outside"} {
			t.Run(action+"/"+fault, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.frame = ""
				r.allowUnobservedFloor = true
				r.underBodyAllowance = fault != "disabled"
				// Model the LiDAR blind spot beneath the starting body. Cells
				// outside that footprint remain measured, including stopping room.
				origin := sitenav.Departure{Position: r.observed.Pose.Position, Yaw: r.observed.Pose.Yaw}
				body := (sitenav.Grid{}).WithDeparture(&origin)
				for cell := range body.Floor {
					delete(r.observed.Grid.Floor, cell)
				}
				switch fault {
				case "obstacle":
					// Full-cell hazards also represent measured drops. The
					// departure allowance must not erase either kind of hazard.
					r.observed.Grid.Obstacles[sitenav.Cell{}] = true
				case "outside":
					r.observed.Grid.Floor = map[sitenav.Cell]bool{}
				}
				owner, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				if action == "turn" {
					err = owner.Look(1, 1)
				} else {
					err = owner.DiscoveryStep(1)
				}
				if fault != "none" {
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
						t.Fatalf("unsafe search start: %v, commands=%v", err, commands.commands)
					}
					return
				}
				if err != nil {
					t.Fatalf("search rejected enabled departure allowance: %v", err)
				}
				start := time.Now()
				for tick := 0; tick < 30 && r.moving; tick++ {
					now := start.Add(time.Duration(tick) * 100 * time.Millisecond)
					r.heartbeat = now
					r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
					r.stepLocked(now)
					command := commands.commands[len(commands.commands)-1]
					if command.Command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
						r.observed.Pose.Position.X += command.Forward * .1
						r.observed.Pose.Yaw += command.Yaw * .1
					}
					if r.moving && (r.departure == nil || r.departure.Position != origin.Position || r.departure.Yaw != origin.Yaw || r.departure.SearchStart != owner.startFloor) {
						t.Fatal("departure allowance followed the moving robot")
					}
				}
				if r.moving || (action == "turn" && r.lookState != 2) || (action == "viewpoint" && r.discoveryState != 2) {
					t.Fatalf("search did not finish its bounded movement: %s", r.message)
				}
				if len(commands.commands) < 2 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("expected movement followed by Stop", commands.commands)
				}
				for cell := range body.Floor {
					if r.observed.Grid.Floor[cell] {
						t.Fatal("departure allowance became measured floor")
					}
				}
			})
		}
	}
}
func TestObjectSearchTurnRetainsStrictFloorUntilStop(t *testing.T) {
	r, commands := readySiteRobot()
	r.frame = ""
	r.allowUnobservedFloor = true
	r.underBodyAllowance = true
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err = owner.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	if !r.strictMeasuredFloor {
		t.Fatal("strict turn policy was not retained")
	}
	r.observed.Pose.Yaw = math.Pi / 12
	r.observed.Grid.Floor = map[sitenav.Cell]bool{}
	r.stepLocked(time.Now())
	if r.moving || r.lookState != 3 || r.strictMeasuredFloor || !strings.Contains(r.motionFailure, "unobserved floor") || len(commands.commands) != 1 {
		t.Fatal("automatic turn crossed unknown floor", r.motionFailure)
	}
}

func TestObjectSearchUsesPartialTurnOnMeasuredFloor(t *testing.T) {
	r, commands := readySiteRobot()
	r.underBodyAllowance = true
	delete(r.observed.Grid.Floor, sitenav.Cell{X: 1, Y: 3})
	p := r.observed.Pose
	if !backtrackTurnRoom(r.observed.Grid, p.Position, p.Yaw, searchTurnSpeed) {
		t.Fatal("retreat planner missed a pocket with room for a partial turn")
	}
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.Look(1, 0); err != nil {
		t.Fatal(err)
	}
	turn := r.lookTurn
	if math.Abs(turn.targetYaw+17*math.Pi/180) > 1e-9 || turn.speed != searchTurnSpeed {
		t.Fatalf("expected a 17° right turn with measured stopping room, got %+v", turn)
	}
	r.stepLocked(time.Now())
	if len(commands.commands) != 1 || commands.commands[0].Yaw != -searchTurnSpeed {
		t.Fatal("expected a bounded right turn", commands.commands)
	}
	r.observed.Pose.Yaw = turn.targetYaw
	r.stepLocked(time.Now())
	if r.lookState != 2 || r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("search turn did not stop at its selected angle", r.message)
	}
}
func TestObjectSearchCompletionCannotReleaseNewOperator(t *testing.T) {
	r, commands := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.observed.Pose.Received = now
	r.observed.Pose.Captured = now
	r.observed.CloudAt = now
	view, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	r.Stop(1)
	owner.Close()
	newer, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()
	before := len(commands.commands)
	if _, err = owner.FinishSearchCameraView(view, [4]float64{}); err == nil {
		t.Fatal(err)
	}
	owner.Close()
	if !r.intentActive || len(commands.commands) != before {
		t.Fatal("old sighting stopped or released newer owner")
	}
}

func TestSearchCameraViewPreservesValidatedControllerCaptureTime(t *testing.T) {
	r, _ := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	now := time.Now()
	r.observed.ClockOffset = 250 * time.Millisecond
	r.observed.Pose.Received = now
	r.observed.Pose.Captured = now
	r.observed.CloudAt = now
	view, err := owner.SearchCameraView(now.Add(r.observed.ClockOffset).UnixNano(), now.Add(-time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if !view.CapturedAt().Equal(now) {
		t.Fatalf("gateway clock was not converted: got %s want %s", view.CapturedAt(), now)
	}
	if _, err := owner.SearchCameraView(now.Add(-time.Second).UnixNano(), now.Add(-2*time.Second)); err == nil {
		t.Fatal("accepted camera without matching controller pose")
	}
}
