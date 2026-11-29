package twinrobot

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestDesktopSearchWalkFromStartingScan(t *testing.T) {
	for _, scenario := range []string{"enabled", "underbody off", "unobserved floor off", "measured obstacle"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, commands := readySiteRobot()
				r.underBodyAllowance = scenario != "underbody off"
				r.allowUnobservedFloor = scenario != "unobserved floor off"
				now := time.Now()
				replayAndreasStartingScan(t, r, now)
				if scenario == "measured obstacle" {
					r.observed.Grid.Obstacles[sitenav.Cell{X: -1, Y: 1}] = true
				}
				search := r.NewDesktopSearchMotion(100)
				err := search.DiscoveryStep(101, 100)
				if scenario != "enabled" {
					if !errors.Is(err, ErrDiscoveryBlocked) || r.moving || len(commands.commands) != 0 {
						t.Fatalf("unexpected departure: err=%v, commands=%v", err, commands.commands)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				r.stepLocked(now)
				if len(commands.commands) != 1 || commands.commands[0].Forward != 0 || commands.commands[0].Lateral != discoveryLateralSpeed || commands.commands[0].Yaw != 0 {
					t.Fatalf("expected a left sidestep with braking room on the captured scan: %v", commands.commands)
				}
			})
		})
	}
}

func TestDesktopSearchShortensTurnAndObeysStop(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.Grid.Obstacles[sitenav.Cell{X: -4, Y: 2}] = true
	search := r.NewDesktopSearchMotion(100)
	if err := search.Look(101, 1); err != nil {
		t.Fatal(err)
	}
	if r.lookTurn.targetYaw <= 0 || r.lookTurn.targetYaw >= lookAngle {
		t.Fatalf("expected a shorter left turn, got %f rad", r.lookTurn.targetYaw)
	}
	r.stepLocked(time.Now())
	if len(commands.commands) != 1 || commands.commands[0].Yaw != searchTurnSpeed {
		t.Fatal(commands.commands)
	}
	r.Stop(200)
	if err := search.Look(102, 1); !errors.Is(err, ErrLocalizationSearchSuperseded) || r.moving || len(commands.commands) != 2 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatalf("stale turn after desktop Stop: %v, %v", err, commands.commands)
	}
}

func TestDesktopSearchRequiresLiveOperatorAndSameOdometry(t *testing.T) {
	for _, scenario := range []string{"expired heartbeat", "odometry reset"} {
		t.Run(scenario, func(t *testing.T) {
			r, commands := readySiteRobot()
			search := r.NewDesktopSearchMotion(100)
			r.heartbeat = time.Now().Add(-time.Second)
			want := ErrOperatorLease
			if scenario == "odometry reset" {
				r.heartbeat = time.Now()
				r.poseEpoch++
				want = ErrLocalizationSearchSuperseded
			}
			before := r.heartbeat
			if err := search.Look(101, 0); !errors.Is(err, want) {
				t.Fatalf("turn: %v, want %v", err, want)
			}
			if err := search.DiscoveryStep(102, 100); !errors.Is(err, want) {
				t.Fatalf("viewpoint: %v, want %v", err, want)
			}
			if r.moving || len(commands.commands) != 0 || r.heartbeat != before {
				t.Fatal("search renewed operator control or started movement")
			}
		})
	}
}
