package twinrobot

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Simulate a discovery translation and the stationary Go2 scan at its end.
// The body pose, encoders, foot loads and four missing odometry cells come
// from the gateway capture that reproduces the reported rear-right floor gap.
func TestGo2ViewpointFootShadowSimulation(t *testing.T) {
	for _, fault := range []string{"clear floor", "unsupported foot", "open edge", "obstacle", "lower return", "drop during turn", "opening during turn", "disabled"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.underBodyAllowance, r.allowUnobservedFloor = true, true
				arrival := sitenav.Point{X: -.135707, Y: -.281377}
				const yaw = 3.124197
				p := &r.observed.Pose
				p.Yaw = yaw
				// Six 100 ms velocity commands reach the controller's 0.4 m viewpoint.
				p.Position = sitenav.Point{X: arrival.X - .6*discoverySpeed*math.Cos(yaw), Y: arrival.Y - .6*discoverySpeed*math.Sin(yaw)}
				owner, err := r.BeginLocalizationSearch(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				if err := owner.DiscoveryStep(1); err != nil {
					t.Fatal(err)
				}
				for tick := 0; r.moving && tick < 20; tick++ {
					r.stepLocked(time.Now())
					cmd := commands.commands[len(commands.commands)-1]
					time.Sleep(100 * time.Millisecond)
					p.Position.X += .1 * cmd.Forward * math.Cos(yaw)
					p.Position.Y += .1 * cmd.Forward * math.Sin(yaw)
					p.Received, p.Captured, r.observed.CloudAt, r.heartbeat = time.Now(), time.Now(), time.Now(), time.Now()
				}
				if r.moving || r.discoveryState != 2 || p.Position.Distance(arrival) > .001 ||
					commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("discovery stopped at %+v: %s", p.Position, r.message)
				}

				joints := []float64{.002082, .798281, -1.495255, .000552, .716441, -1.53767, .060815, .620698, -1.426301, -.069323, .716163, -1.46998}
				loads := []int{96, 93, 89, 101}
				if fault == "unsupported foot" {
					loads[2] = 0
				}
				simulatePlantedViewpoint(t, r, arrival, yaw, joints, loads)
				gap := sitenav.Cell{X: -1, Y: -1}
				simulateViewpointScan(t, r, fault, false)
				if fault == "disabled" {
					r.underBodyAllowance = false
				}

				if err := owner.DiscoveryStep(2); !errors.Is(err, ErrDiscoveryBlocked) {
					t.Fatalf("unexpected walking clearance: %v", err)
				}
				before := len(commands.commands)
				err = owner.Look(3, 0)
				switch fault {
				case "unsupported foot", "open edge", "obstacle", "lower return", "disabled":
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != before {
						t.Fatalf("unsafe preflight: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for tick := 0; tick < 30 && r.moving; tick++ {
					if tick == 1 {
						simulateViewpointScan(t, r, fault, true)
					}
					r.stepLocked(time.Now())
					cmd := commands.commands[len(commands.commands)-1]
					if tick == 0 && (cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Yaw == 0) {
						t.Fatalf("expected a turn in place: %v", cmd)
					}
					if cmd.Forward != 0 || cmd.Lateral != 0 || r.observed.Grid.Floor[gap] {
						t.Fatal("turn allowance authorized translation or changed measured floor")
					}
					time.Sleep(100 * time.Millisecond)
					p.Yaw += .1 * cmd.Yaw
					p.Received, p.Captured, r.observed.CloudAt, r.heartbeat = time.Now(), time.Now(), time.Now(), time.Now()
				}
				if r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("missing terminal stop")
				}
				if fault == "clear floor" {
					if r.lookState != 2 {
						t.Fatal(r.message)
					}
					simulatePlantedViewpoint(t, r, p.Position, p.Yaw, joints, loads)
					if err := owner.DiscoveryStep(4); !errors.Is(err, ErrDiscoveryBlocked) {
						t.Fatalf("walk into persistent unmeasured floor: %v", err)
					}
					// Once the sensor sees the floor from the new heading, the
					// search can continue to a second measured viewpoint.
					simulateViewpointScan(t, r, "visible floor", false)
					if err := owner.DiscoveryStep(5); err != nil {
						t.Fatal(err)
					}
					r.stepLocked(time.Now())
					cmd := commands.commands[len(commands.commands)-1]
					if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || cmd.Forward <= 0 {
						t.Fatalf("expected measured forward step: %v", cmd)
					}
				}
				if fault != "clear floor" && (r.lookState != 3 || len(commands.commands) != before+2) {
					t.Fatalf("hazard did not stop next command: %s", r.message)
				}
			})
		})
	}
}

func simulatePlantedViewpoint(t *testing.T, r *SiteRobot, position sitenav.Point, yaw float64, joints []float64, loads []int) {
	t.Helper()
	motors := make([]map[string]float64, len(joints))
	for i, q := range joints {
		motors[i] = map[string]float64{"q": q}
	}
	for i := 0; i < 5; i++ {
		time.Sleep(50 * time.Millisecond)
		now := time.Now()
		pose := map[string]any{"stamp": map[string]any{"sec": now.Unix(), "nanosec": now.Nanosecond()}, "position": []float64{position.X, position.Y, .313304}, "imu_state": map[string]any{"quaternion": []float64{math.Cos(yaw / 2), 0, 0, math.Sin(yaw / 2)}}}
		for _, sample := range []struct {
			topic string
			data  any
		}{{sitenav.PoseTopic, pose}, {sitenav.JointTopic, map[string]any{"foot_force": loads, "motor_state": motors}}} {
			raw, err := json.Marshal(map[string]any{"topic": sample.topic, "data": sample.data})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.observed.Receive(sample.topic, raw, false, now, now); err != nil {
				t.Fatal(err)
			}
		}
		r.observed.CloudAt = now
	}
}

// Build a Unitree occupancy packet with 5 cm voxels. The captured shadow
// lies across four 10 cm planner cells. The diagonal opening is on the far
// side of the shadow, outside the right-turn sweep.
func simulateViewpointScan(t *testing.T, r *SiteRobot, fault string, inTurn bool) {
	t.Helper()
	const layer = 2048
	const floorLayer = 3
	raw := make([]byte, 7*layer)
	gap := sitenav.Cell{X: -1, Y: -1}
	shadow := map[sitenav.Cell]bool{gap: true, {X: 0, Y: -1}: true, {X: 1, Y: -1}: true, {X: 1, Y: 0}: true}
	if fault == "open edge" || fault == "opening during turn" && inTurn {
		shadow[sitenav.Cell{X: 2, Y: 1}] = true
	}
	// Offset voxel centers from cell boundaries so rounding cannot shift them.
	origin := []float64{-3.175, -3.175, -.175}
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			c := sitenav.Cell{X: x/2 - 32, Y: y/2 - 32}
			z := floorLayer
			if shadow[c] && fault != "visible floor" {
				switch {
				case c == gap && fault == "obstacle":
					z = 6
				case c == gap && fault == "lower return", fault == "drop during turn" && inTurn:
					z = 0
				default:
					continue
				}
			}
			raw[z*layer+y*16+x/8] |= 1 << (7 - x%8)
		}
	}
	now := time.Now()
	packet := voxelCloudPacket(t, now, raw, origin)
	if err := r.observed.Receive(sitenav.CloudTopic, packet.Data, true, now, now); err != nil {
		t.Fatal(err)
	}
	if err := r.observed.Ready(now); err != nil {
		t.Fatal(err)
	}
	if fault == "drop during turn" && inTurn && !r.observed.Grid.Obstacles[gap] {
		t.Fatal("simulated lower surface was not classified as a drop")
	}
}
