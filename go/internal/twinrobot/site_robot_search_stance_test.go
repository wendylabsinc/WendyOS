package twinrobot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Replay the last stationary LiDAR packet and repeat the corresponding pose
// and joint measurements at the capture's 20 Hz sport/lowstate stream rate.
func replaySearchStance(t *testing.T, r *SiteRobot, now time.Time) {
	t.Helper()
	captured := time.Unix(0, 1795878554028247816)
	o := &r.observed
	*o = sitenav.Observations{AllowArrivalTime: true, ClockOffset: captured.Sub(now)}
	for i := 0; i < 5; i++ {
		at := now.Add(time.Duration(i-4)*50*time.Millisecond - 40*time.Millisecond)
		stamp := at.Add(o.ClockOffset)
		pose := fmt.Sprintf(`{"topic":"rt/lf/sportmodestate","data":{
		  "stamp":{"sec":%d,"nanosec":%d},"position":[-0.110044,-0.014727,0.310430],
		  "imu_state":{"quaternion":[0.756904,0.009023,0.004334,-0.653450]}}}`, stamp.Unix(), stamp.Nanosecond())
		if err := o.Receive(sitenav.PoseTopic, []byte(pose), false, at, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(20 * time.Millisecond)
		joints := `{"topic":"rt/lf/lowstate","data":{"foot_force":[84,85,73,93],"motor_state":[
		  {"q":-0.117666},{"q":0.806093},{"q":-1.422052},
		  {"q":0.015055},{"q":0.699213},{"q":-1.513359},
		  {"q":0.050157},{"q":0.779534},{"q":-1.482791},
		  {"q":0.087272},{"q":0.561930},{"q":-1.334458}]}}`
		if err := o.Receive(sitenav.JointTopic, []byte(joints), false, at, at); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("testdata/go2-standing-blind-spot.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Receive(sitenav.CloudTopic, raw, true, now, now); err != nil {
		t.Fatal(err)
	}
}

func TestSearchFromPlantedStance(t *testing.T) {
	for _, fault := range []string{"none", "disabled", "open edge", "measured drop", "new obstacle"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.underBodyAllowance = fault != "disabled"
				r.frame = "" // an unaligned room search
				now := time.Now()
				replaySearchStance(t, r, now)
				gap := sitenav.Cell{X: 1, Y: -1} // 7 cm ahead and 25 cm left of the base
				outside := sitenav.Cell{X: 2, Y: -1}
				if r.observed.Grid.Floor[gap] || r.observed.Grid.Obstacles[gap] || !r.observed.Grid.Floor[outside] {
					t.Fatal("capture lacks the isolated floor gap beside the planted feet")
				}
				switch fault {
				case "open edge":
					delete(r.observed.Grid.Floor, outside)
				case "measured drop":
					r.observed.Grid.Obstacles[gap] = true
				}

				owner, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				err = owner.DiscoveryStep(1)
				if fault == "disabled" || fault == "open edge" || fault == "measured drop" {
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
						t.Fatalf("unsafe departure: err=%v, commands=%v", err, commands.commands)
					}
					return
				}
				if err != nil {
					t.Fatalf("capture blocked departure: %v", err)
				}
				r.stepLocked(now)
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE ||
					commands.commands[0].Forward <= 0 || commands.commands[0].Yaw != 0 || r.observed.Grid.Floor[gap] {
					t.Fatalf("search did not walk forward on the measured scan: %v", commands.commands)
				}
				if fault == "new obstacle" {
					r.observed.Grid.Obstacles[gap] = true
					r.stepLocked(now.Add(100 * time.Millisecond))
					if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatalf("overlapping hazard failed to stop the leg: %v", commands.commands)
					}
					return
				}
				for tick := 0; tick < 40 && r.moving; tick++ {
					last := commands.commands[len(commands.commands)-1]
					time.Sleep(100 * time.Millisecond)
					now = time.Now()
					// Simulate odometry as the robot obeys the previous command.
					// The recorded stationary room is fixed in the odometry frame.
					p := &r.observed.Pose
					p.Position.X += .1 * last.Forward * math.Cos(p.Yaw)
					p.Position.Y += .1 * last.Forward * math.Sin(p.Yaw)
					p.Received, p.Captured, r.observed.CloudAt = now, now, now
					r.heartbeat = now
					r.stepLocked(now)
				}
				last := commands.commands[len(commands.commands)-1]
				if r.moving || r.discoveryState != 2 || last.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("search failed to stop at its selected viewpoint: %v", commands.commands)
				}
			})
		})
	}
}

func TestLocalizationLookFromPlantedStance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, commands := readySiteRobot()
		r.frame = ""
		r.underBodyAllowance = true
		now := time.Now()
		replaySearchStance(t, r, now)
		owner, err := r.BeginLocalizationSearch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		if err := owner.Look(1, 1); err != nil {
			t.Fatal(err)
		}
		r.stepLocked(now)
		if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE ||
			commands.commands[0].Yaw <= 0 || commands.commands[0].Forward != 0 {
			t.Fatalf("expected a left turn in place: %v", commands.commands)
		}
		// Losing the enclosing floor invalidates the same departure on the
		// next tick, even though the robot is already executing the turn.
		delete(r.observed.Grid.Floor, sitenav.Cell{X: 2, Y: -1})
		r.stepLocked(now.Add(100 * time.Millisecond))
		if r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatalf("turn continued after losing floor coverage: %v", commands.commands)
		}
	})
}
