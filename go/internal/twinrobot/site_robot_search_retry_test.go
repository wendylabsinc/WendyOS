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
		replayStandingScan(t, r, now, 1795893465541050175, "go2-andreas-standing-floor.bin",
			`"position":[-0.018143,0.192173,0.314398],"imu_state":{"quaternion":[0.999063,-0.013099,0.002429,0.041184]}`,
			`"foot_force":[113,129,94,108],"motor_state":[{"q":0.085058},{"q":0.756771},{"q":-1.538523},{"q":0.065165},{"q":0.85484},{"q":-1.445874},{"q":0.050203},{"q":0.684675},{"q":-1.417534},{"q":-0.114103},{"q":0.738902},{"q":-1.509567}]`)
		if err := owner.DiscoveryStep(2); !errors.Is(err, ErrDiscoveryBlocked) {
			t.Fatalf("unexpected walk on captured shadow: %v", err)
		}
		if err := owner.Look(3, 0); err != nil {
			t.Fatal(err)
		}
		r.stepLocked(now)
		if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || commands.commands[0].Forward != 0 || commands.commands[0].Yaw == 0 {
			t.Fatalf("expected in-place look: %v", commands.commands)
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
