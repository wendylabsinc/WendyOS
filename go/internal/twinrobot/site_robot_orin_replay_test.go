package twinrobot

import (
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Actual Orin occupancy packets and their paired odometry. Rebase the clock
// so every run exercises the controller's normal observation freshness checks.
func orinSearch(t *testing.T, evening bool) (*SiteRobot, *LocalizationSearchOwner, *robotCommands) {
	t.Helper()
	r, commands := readySiteRobot()
	r.frame = ""
	r.allowUnobservedFloor, r.underBodyAllowance = true, true
	name, stamp, pose := "afternoon", int64(1795876066587990816), `"position":[0.01223,0.032515,0.308895],"imu_state":{"quaternion":[-0.825962,0.025409,0.005375,-0.563127]}`
	if evening {
		name, stamp, pose = "evening", 1795898068163635348, `"position":[0.499682,-0.392912,0.309718],"imu_state":{"quaternion":[0.589072,0.020099,0.026243,-0.807404]}`
	}
	replayStandingScan(t, r, time.Now(), stamp, "go2-orin-"+name+".bin", pose, "")
	owner, err := r.BeginLocalizationSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	return r, owner, commands
}

func TestOrinAfternoonSearchKeepsFullTurn(t *testing.T) {
	r, o, commands := orinSearch(t, false)
	if err := o.LookForLocalization(1, 0); err != nil {
		t.Fatal(err)
	}
	for _, deg := range []float64{0, 15, 30, 45, 60} {
		r.observed.Pose.Yaw = r.lookTurn.startYaw + deg*math.Pi/180
		r.stepLocked(time.Now())
		cmd := commands.commands[len(commands.commands)-1]
		if deg < 60 && (cmd.Yaw != 1 || !r.moving) {
			t.Fatalf("turn stopped at %.0f degrees: %s", deg, r.message)
		}
	}
	if r.lookState != 2 || r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal(r.message)
	}
}

func TestOrinEveningSearchUsesOneClearLease(t *testing.T) {
	for _, scenario := range []string{"target reached", "little rotation", "new obstacle", "stop failed"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, o, commands := orinSearch(t, true)
				if err := o.LookForLocalization(1, -1); !errors.Is(err, ErrDiscoveryBlocked) {
					t.Fatalf("right side must stay blocked: %v", err)
				}
				if err := o.LookForLocalization(2, 0); err != nil {
					t.Fatal(err)
				}
				start := r.observed.Pose.Yaw
				// Keep fresh data arriving past the lease. Only the first tick may
				// dispatch MOVE, even when the robot takes many updates to turn.
				for tick := 0; tick <= 7 && r.moving; tick++ {
					now := time.Now()
					angle := math.Min(5, float64(tick)*2)
					if scenario == "target reached" {
						angle = float64(tick) * 6
					}
					r.observed.Pose.Yaw = start + angle*math.Pi/180
					r.observed.Pose.Captured, r.observed.Pose.Received, r.observed.CloudAt, r.heartbeat = now, now, now, now
					if tick == 1 && scenario == "new obstacle" {
						r.observed.Grid.Obstacles[sitenav.Cell{X: 4, Y: -4}] = true
					}
					if scenario == "stop failed" {
						commands.stopError = errLookTest{}
					}
					r.stepLocked(now)
					if tick == 1 && scenario == "new obstacle" && r.moving {
						t.Fatal("continued with newly occupied footprint")
					}
					time.Sleep(100 * time.Millisecond)
				}
				if r.moving || len(commands.commands) != 2 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || commands.commands[0].Yaw != 1 || commands.commands[0].Forward != 0 || commands.commands[0].Lateral != 0 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("expected one left turn command and one Stop, got %v (%s)", commands.commands, r.message)
				}
				if (r.lookState == 2) != (scenario == "target reached") || r.stopUnconfirmed != (scenario == "stop failed") {
					t.Fatalf("outcome state=%d unconfirmed=%v: %s", r.lookState, r.stopUnconfirmed, r.message)
				}
			})
		})
	}
}

func TestOrinTurnRechecksClearanceBeforeFirstMove(t *testing.T) {
	for _, fault := range []string{"new obstacle", "stale scan", "expired operator"} {
		t.Run(fault, func(t *testing.T) {
			r, o, commands := orinSearch(t, true)
			if err := o.LookForLocalization(1, 0); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			switch fault {
			case "new obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 4, Y: -4}] = true
			case "stale scan":
				r.observed.CloudAt = now.Add(-2 * sitenav.MaxAge)
			case "expired operator":
				r.heartbeat = now.Add(-time.Second)
			}
			r.stepLocked(now)
			if r.moving || r.lookState != 3 || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("dispatched on invalid preflight: %v", commands.commands)
			}
		})
	}
}
