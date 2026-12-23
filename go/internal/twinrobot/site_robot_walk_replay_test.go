package twinrobot

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// The Nov 29 decision grid contains measured 10 cm floor cells and individual
// 5 cm raised footprints. The packet reconstructs floor at z=0 and those
// footprints at z=0.2. The diagnostic did not record their original heights.
func TestRecordedShortBendWithDelayedOdometry(t *testing.T) {
	raw, err := os.ReadFile("testdata/go2-short-bend-occupancy.bin")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		r, commands := readySiteRobot()
		r.frame = ""
		p := &r.observed.Pose
		p.Position, p.Yaw = sitenav.Point{X: .358222, Y: .195618}, .08591226133792743
		r.discoveryHistory = discoveryHistory{root: 1, visited: []sitenav.Point{{X: .324905, Y: .182344}}}
		now := time.Now()
		packet := voxelCloudPacket(t, now, raw, []float64{-3.175, -3.175, 0})
		if err := r.observed.Receive(sitenav.CloudTopic, packet.Data, true, now, now); err != nil {
			t.Fatal(err)
		}
		if err := r.DiscoveryStep(1, 1); err != nil {
			t.Fatal(err)
		}
		first := r.discoveryMove
		if first.nextView == nil || math.Abs(first.origin.Distance(first.target)-.1) > .001 {
			t.Fatalf("expected a 10 cm first leg on the captured grid, got %+v", first)
		}
		goal := *first.nextView
		actual, previous := p.Position, p.Position
		const tick = 100 * time.Millisecond
		var wasWalking, turned bool
		for i := 0; i < 120 && r.moving; i++ {
			now := time.Now()
			p.Position, p.Captured = actual, now
			if !turned {
				p.Position, p.Captured = previous, now.Add(-tick)
			}
			p.Received, r.observed.CloudAt, r.heartbeat = now, now, now
			previous = actual
			r.stepLocked(now)
			cmd := commands.commands[len(commands.commands)-1]
			distance := cmd.Forward * tick.Seconds()
			if wasWalking && cmd.Command == pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				distance = discoverySpeed * tick.Seconds()
			}
			wasWalking = cmd.Forward > 0
			turned = turned || cmd.Yaw != 0
			actual.X += distance * math.Cos(p.Yaw)
			actual.Y += distance * math.Sin(p.Yaw)
			p.Yaw += cmd.Yaw * tick.Seconds()
			time.Sleep(tick)
		}
		if !turned || r.discoveryState != 2 || actual.Distance(goal) > .12 || r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
			t.Fatalf("ended at %+v, goal %+v, state %d: %s", actual, goal, r.discoveryState, r.message)
		}
	})
}

// A scan after the rejected 0.5 m forward command showed one raised return
// 44 cm behind and 24 cm left. Move that same voxel outboard as a control.
func TestForwardWalkChecksSingleRearCornerReturn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		y       int
		blocked bool
	}{
		{"rear left safety margin", 64, true},
		{"outside the sweep", 68, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, commands := readySiteRobot()
			now := time.Now()
			raw := make([]byte, 5*2048)
			for i := range raw[:2048] {
				raw[i] = 255
			}
			const x = 50
			raw[4*2048+tc.y*16+x/8] = 1 << (7 - x%8)
			packet := voxelCloudPacket(t, now, raw, []float64{-2.94, -2.96, 0})
			if err := r.observed.Receive(sitenav.CloudTopic, packet.Data, true, now, now); err != nil {
				t.Fatal(err)
			}
			if tc.blocked {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				got := r.ExecuteCommand(ctx, Command{Action: "forward", DistanceMeters: .5})
				if got.State != "rejected" || len(commands.commands) != 0 || !strings.Contains(got.Message, "obstacle or drop") {
					t.Fatalf("rear obstacle: %s, %s, commands %v", got.State, got.Message, commands.commands)
				}
				return
			}
			done, cancel := startWalkCommand(t, r, "forward", .5)
			r.mu.Lock()
			r.stepLocked(time.Now())
			r.mu.Unlock()
			cancel()
			got := <-done
			if got.State != "canceled" || len(commands.commands) != 2 || commands.commands[0].Forward <= 0 || commands.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("clear walk: %s, %s, commands %v", got.State, got.Message, commands.commands)
			}
		})
	}
}
