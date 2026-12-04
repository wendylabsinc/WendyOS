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

func replayAndreasStartingScan(t *testing.T, r *SiteRobot, now time.Time) {
	t.Helper()
	replayStandingScan(t, r, now, 1795893465541050175, "go2-andreas-standing-floor.bin",
		`"position":[-0.018143,0.192173,0.314398],"imu_state":{"quaternion":[0.999063,-0.013099,0.002429,0.041184]}`,
		`"foot_force":[113,129,94,108],"motor_state":[{"q":0.085058},{"q":0.756771},{"q":-1.538523},{"q":0.065165},{"q":0.85484},{"q":-1.445874},{"q":0.050203},{"q":0.684675},{"q":-1.417534},{"q":-0.114103},{"q":0.738902},{"q":-1.509567}]`)
}

// Replay the stationary pose, lowstate and cropped local voxel map from
// andreas-dog. A chat search can open its observer before any pose arrives.
func TestGo2SearchBeforeFirstOdometry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, commands := readySiteRobot()
		r.observed = sitenav.Observations{}
		r.underBodyAllowance, r.allowUnobservedFloor = true, true
		owner, err := r.BeginLocalizationSearch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		if err := owner.Look(1, 0); !errors.Is(err, ErrObservationUnavailable) {
			t.Fatalf("look without measurements: %v", err)
		}
		now := time.Now()
		replayAndreasStartingScan(t, r, now)
		if err := owner.DiscoveryStep(2); err != nil {
			t.Fatal(err)
		}
		r.stepLocked(now)
		if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || commands.commands[0].Forward != 0 || commands.commands[0].Lateral != discoveryLateralSpeed || commands.commands[0].Yaw != 0 {
			t.Fatalf("expected a left sidestep with braking room from the captured starting shadow: %v", commands.commands)
		}
	})
}

func TestGo2SettledDiscoveryFloorGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		r, commands := discoveryTurnFixture(1, now)
		p := &r.observed.Pose
		p.Yaw = math.Remainder(r.discoveryMove.yaw, 2*math.Pi)
		// Center this grid cell 11 cm behind and 25 cm right of the
		// settled pose. It is outside the body and inside the drift margin.
		gap := sitenav.Cell{X: 0, Y: 0}
		c, s := math.Cos(p.Yaw), math.Sin(p.Yaw)
		p.Position = sitenav.Point{X: .05 + .11*c - .25*s, Y: .05 + .11*s + .25*c}
		r.discoveryMove.origin = p.Position
		r.discoveryMove.target = sitenav.Point{X: p.Position.X + .4*c, Y: p.Position.Y + .4*s}
		r.discoveryHistory = discoveryHistory{root: 1, starts: 1, visited: []sitenav.Point{p.Position}}
		r.stepLocked(now)
		delete(r.observed.Grid.Floor, gap)
		for i := 0; i < 3 && r.moving; i++ {
			time.Sleep(100 * time.Millisecond)
			now = time.Now()
			p.Received, p.Captured, r.observed.CloudAt, r.heartbeat = now, now, now, now
			r.stepLocked(now)
		}
		if r.moving || r.discoveryState != 3 || !r.motionRecoveryAllowed {
			t.Fatalf("expected recoverable floor stop: %s", r.message)
		}
		for _, cmd := range commands.commands {
			if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("moved on unknown floor: %v", cmd)
			}
		}
		r.observed.Grid.Floor[gap] = true
		if err := r.DiscoveryStep(1, 1); err != nil {
			t.Fatal(err)
		}
		r.stepLocked(now)
		if commands.commands[len(commands.commands)-1].Forward <= 0 {
			t.Fatal("freshly measured path did not resume")
		}
	})
}

func TestGo2DiscoveryTurnDriftRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		angle, rotation, drift float64
		fault                  string
		recover                bool
	}{
		{"reported 90 degree turn", math.Pi / 2, 1.375, .061, "", true},
		{"reported 30 degree turn", math.Pi / 6, .493, .061, "", true},
		{"drift outside planned margin", math.Pi / 2, 1.375, .101, "", false},
		{"continued drift after Stop", math.Pi / 2, 1.375, .061, "sliding", false},
		{"unconfirmed Stop", math.Pi / 2, 1.375, .061, "unconfirmed", false},
		{"lost measurements while settling", math.Pi / 2, 1.375, .061, "stale", false},
		{"displacement without rotation", math.Pi / 6, 0, .07, "", false},
		{"reverse rotation", math.Pi / 2, -.09, .061, "", false},
		{"angular overshoot", math.Pi / 6, .70, .061, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				r, commands := discoveryTurnFixture(1, now)
				m := r.discoveryMove
				m.yaw = m.startYaw + tc.angle
				p := &r.observed.Pose
				p.Yaw = math.Remainder(m.startYaw+tc.rotation, 2*math.Pi)
				p.Position.X = tc.drift
				if tc.fault == "unconfirmed" {
					commands.stopError = errors.New("STOP lost")
				}
				r.stepLocked(now)
				if len(commands.commands) != 1 && tc.fault != "unconfirmed" {
					t.Fatalf("expected immediate Stop, got %v", commands.commands)
				}
				if r.Status().MotionRecoveryAllowed {
					t.Fatal("allowed recovery before stationary odometry")
				}
				for tick := 0; tick < 5 && r.moving; tick++ {
					time.Sleep(100 * time.Millisecond)
					now = time.Now()
					r.heartbeat, r.observed.CloudAt = now, now
					if tick > 0 {
						p.Captured, p.Received = now, now
					}
					switch tc.fault {
					case "sliding":
						p.Position.X += .02
					case "stale":
						r.observed.CloudAt = time.Time{}
					}
					r.stepLocked(now)
					if tick <= 1 && r.Status().MotionRecoveryAllowed {
						t.Fatal("accepted stale or single stationary pose")
					}
				}
				for _, cmd := range commands.commands {
					if cmd.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						t.Fatalf("continued the discarded turn: %+v", cmd)
					}
				}
				status := r.Status()
				if status.Moving || status.DiscoveryState != 3 || status.MotionRecoveryAllowed != tc.recover {
					t.Fatalf("moving=%t state=%d recovery=%t: %s", status.Moving, status.DiscoveryState, status.MotionRecoveryAllowed, status.Message)
				}
				if tc.recover {
					r.discoveryHistory.root, r.discoveryHistory.starts = 1, 1
					if err := r.DiscoveryStep(1, 1); err != nil {
						t.Fatal(err)
					}
					if r.discoveryMove.origin != p.Position || r.discoveryHistory.starts != 2 {
						t.Fatal("did not replan from the measured position within the original budget")
					}
				}
			})
		})
	}
}

// The Orin stopped 64.5 degrees into a 75-degree viewpoint turn after 7 cm
// of drift. All three starts had been used, including this unfinished walk.
func TestDiscoveryCompletesLastWalkAfterTurnDrift(t *testing.T) {
	for _, fault := range []string{"clear", "obstacle", "pre-stop scan", "outside margin"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				r, commands := discoveryTurnFixture(-1, now)
				m := r.discoveryMove
				m.yaw = m.startYaw - 75*math.Pi/180
				m.target = sitenav.Point{X: discoveryDistance * math.Cos(m.yaw), Y: discoveryDistance * math.Sin(m.yaw)}
				m.canReplanTurn = true
				r.discoveryHistory.starts = 3
				p := &r.observed.Pose
				p.Yaw, p.Position.X = m.startYaw-64.5*math.Pi/180, .07
				if fault == "outside margin" {
					p.Position.X = .101
				}
				r.stepLocked(now)
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("turn drift did not stop the robot")
				}
				if fault == "obstacle" {
					r.observed.Grid.Obstacles[sitenav.Cell{}] = true
				}
				walked := false
				for tick := 0; tick < 35 && r.moving; tick++ {
					time.Sleep(100 * time.Millisecond)
					now = time.Now()
					p.Captured, p.Received, r.heartbeat = now, now, now
					if fault != "pre-stop scan" {
						r.observed.CloudAt = now
					}
					before := len(commands.commands)
					r.stepLocked(now)
					if len(commands.commands) == before {
						continue
					}
					cmd := commands.commands[before]
					if cmd.Command == pb.UnitreeCommand_UNITREE_COMMAND_STOP {
						continue
					}
					if fault != "clear" || tick < 2 || cmd.Forward <= 0 || cmd.Yaw != 0 {
						t.Fatal("unexpected movement after Stop", tick, cmd)
					}
					walked = true
					p.Position.X += .1 * cmd.Forward * math.Cos(p.Yaw)
					p.Position.Y += .1 * cmd.Forward * math.Sin(p.Yaw)
				}
				if r.moving || walked != (fault == "clear") || (r.discoveryState == 2) != walked || r.discoveryHistory.starts != 3 {
					t.Fatalf("walked=%t state=%d moving=%t starts=%d: %s", walked, r.discoveryState, r.moving, r.discoveryHistory.starts, r.message)
				}
			})
		})
	}
}
