package twinrobot

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// On this firmware the sport-state foot arrays are zero. Joint angles and
// loads arrive together on lowstate, without a capture stamp or motor speeds.
func observeSearchStance(t *testing.T, r *SiteRobot, last, now time.Time, frontRightForce int, x float64) {
	t.Helper()
	r.observed.Pose = sitenav.Pose{}
	receive := func(topic string, data any, at time.Time) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"topic": topic, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.observed.Receive(topic, raw, false, at, at); err != nil {
			t.Fatal(err)
		}
	}

	// A wide but level stance. With yaw zero the front-right foot center
	// lies near (0.24, -0.23), outside the nominal 31 cm body width.
	var motors []map[string]float64
	for _, hip := range []float64{-.32, .32, -.32, .32} { // FR, FL, RR, RL
		for _, q := range []float64{hip, .60, -1.50} {
			motors = append(motors, map[string]float64{"q": q})
		}
	}
	joints := map[string]any{"motor_state": motors, "foot_force": []int{frontRightForce, 86, 86, 94}}
	observePose := func(at time.Time) {
		receive(sitenav.PoseTopic, map[string]any{
			"position":           []float64{x, 0, .285},
			"stamp":              map[string]any{"sec": at.Unix(), "nanosec": at.Nanosecond()},
			"imu_state":          map[string]any{"quaternion": []float64{1, 0, 0, 0}},
			"foot_position_body": [12]float64{},
			"foot_force":         [4]int{},
		}, at)
	}
	for i := 0; i < 5; i++ {
		at := last.Add(time.Duration(i-4) * 40 * time.Millisecond)
		observePose(at)
		receive(sitenav.JointTopic, joints, at)
	}
	if now.After(last) {
		// Fresh pose and LiDAR isolate expiry of the lowstate contacts.
		observePose(now)
	}
}

func TestObjectSearchUsesLoadedDepartureFoot(t *testing.T) {
	foot := sitenav.Cell{X: 2, Y: -3}
	for _, action := range []string{"look", "viewpoint"} {
		for _, fault := range []string{"none", "unloaded", "stale", "disabled", "unknown-neighbor", "drop"} {
			t.Run(action+"/"+fault, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.frame = ""
				r.underBodyAllowance = fault != "disabled"
				r.allowUnobservedFloor = true
				delete(r.observed.Grid.Floor, foot)
				now := time.Now()
				last := now
				if fault == "stale" {
					last = now.Add(-time.Second)
				}
				load := 90
				if fault == "unloaded" {
					load = 0
				}
				observeSearchStance(t, r, last, now, load, 0)
				switch fault {
				case "unknown-neighbor":
					delete(r.observed.Grid.Floor, sitenav.Cell{X: 1, Y: -3})
				case "drop":
					r.observed.Grid.Obstacles[foot] = true
				}
				owner, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				if action == "look" {
					err = owner.Look(1, -1)
				} else {
					err = owner.DiscoveryStep(1)
				}
				if r.observed.Grid.Floor[foot] {
					t.Fatal("departure contact mutated the measured floor")
				}
				if fault != "none" && !(fault == "unknown-neighbor" && action == "look") {
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
						t.Fatalf("unsafe departure: err=%v, moving=%v, commands=%v", err, r.moving, commands.commands)
					}
					return
				}
				if err != nil {
					t.Fatalf("loaded foot blocked search departure: %v", err)
				}
				r.stepLocked(time.Now())
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
					t.Fatalf("expected an approved movement command, got %v", commands.commands)
				}
				// A newer LiDAR scan identifying a drop at the very same
				// contact must stop the command before the next MOVE.
				r.observed.Grid.Obstacles[foot] = true
				r.stepLocked(time.Now())
				if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("new drop overruled by the starting contact: %v", commands.commands)
				}
			})
		}
	}
}

// A sole can straddle a grid line. Replay real lowstate and pose messages
// with that line passing through the planted front-right foot.
func TestSearchWithFootAcrossGridLine(t *testing.T) {
	for _, action := range []string{"turn", "walk"} {
		for _, fault := range []string{"none", "open edge", "obstacle", "drop after start", "stale feet"} {
			t.Run(action+"/"+fault, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.underBodyAllowance = true
				now := time.Now()
				last := now
				if fault == "stale feet" {
					last = now.Add(-time.Second)
				}
				observeSearchStance(t, r, last, now, 90, -.04)
				left := sitenav.Cell{X: 1, Y: -3}
				right := sitenav.Cell{X: 2, Y: -3}
				delete(r.observed.Grid.Floor, left)
				delete(r.observed.Grid.Floor, right)
				switch fault {
				case "open edge":
					delete(r.observed.Grid.Floor, sitenav.Cell{X: 1, Y: -4})
				case "obstacle":
					r.observed.Grid.Obstacles[right] = true
				}
				owner, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				if action == "walk" {
					err = owner.DiscoveryStep(1)
				} else {
					err = owner.Look(1, -1)
				}
				if fault == "open edge" || fault == "obstacle" || fault == "stale feet" {
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
						t.Fatalf("unsafe turn: err=%v moving=%v commands=%v", err, r.moving, commands.commands)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				r.stepLocked(now)
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || (action == "turn" && commands.commands[0].Yaw >= 0) || (action == "walk" && commands.commands[0].Forward <= 0) {
					t.Fatalf("expected movement: %v", commands.commands)
				}
				if r.observed.Grid.Floor[left] || r.observed.Grid.Floor[right] {
					t.Fatal("stance changed the measured floor")
				}
				if fault == "drop after start" {
					r.observed.Grid.Obstacles[left] = true
					r.stepLocked(now.Add(100 * time.Millisecond))
					if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatalf("turn continued after detecting a drop: %v", commands.commands)
					}
				}
			})
		}
	}
}
