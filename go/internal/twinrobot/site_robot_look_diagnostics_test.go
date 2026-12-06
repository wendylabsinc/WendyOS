package twinrobot

import (
	"math"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestLookTranslationDriftClassificationKeepsProtectiveStop(t *testing.T) {
	for _, direction := range []int{-1, 1} {
		for _, tc := range []struct {
			name                   string
			progress, drift        float64
			epoch, stopFails, want bool
		}{
			{name: "translated new bearing", progress: .5, drift: .09, want: true},
			{name: "no new bearing", progress: .1, drift: .09, want: true},
			{name: "wrong way", progress: -.1, drift: .09},
			{name: "small wrong way", progress: -.01, drift: .09},
			{name: "overshoot", progress: lookAngle + lookStopMargin + .01, drift: .09},
			{name: "small overshoot", progress: lookAngle + .01, drift: .09},
			{name: "rotation only", progress: lookAngle + lookStopMargin + .01},
			{name: "epoch", progress: .5, drift: .09, epoch: true},
			{name: "Stop fails", progress: .5, drift: .09, stopFails: true, want: true},
		} {
			t.Run(tc.name+map[int]string{-1: "/right", 1: "/left"}[direction], func(t *testing.T) {
				r, commands := readySiteRobot()
				r.poseEpoch = 7
				r.observed.Pose.Yaw = float64(direction) * 3.05
				if err := r.Look(1, direction); err != nil {
					t.Fatal(err)
				}
				turn := r.lookTurn
				r.observed.Pose.Position.X += tc.drift
				r.observed.Pose.Yaw = math.Remainder(turn.startYaw+float64(direction)*tc.progress, 2*math.Pi)
				if tc.epoch {
					r.poseEpoch++
				}
				if tc.stopFails {
					commands.stopError = errLookTest{}
				}
				r.stepLocked(time.Now())
				s := r.Status()
				d := s.LookDiagnostics
				if s.Moving || s.MotionRecoveryAllowed || s.LookState != 3 || d == nil || d.DriftStop != tc.want || s.StopUnconfirmed != tc.stopFails {
					t.Fatalf("changed protective stop or classification: %+v diagnostic=%+v", s, d)
				}
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || d.CommandSequence != 1 || d.Epoch != 7 || math.Abs(d.ProgressRadians-tc.progress) > 1e-10 {
					t.Fatal("diagnostic changed motion or lost the stopped turn")
				}
				s.LookDiagnostics.ProgressRadians = 99
				if r.lookDiagnostics.ProgressRadians == 99 {
					t.Fatal("snapshot aliases retained stop")
				}
				r.Stop(2)
				s = r.Status()
				if s.CommandSequence != 2 || s.LookDiagnostics.CommandSequence != 1 {
					t.Fatal("operator Stop did not supersede diagnostic")
				}
			})
		}
	}
}

func TestDiscoveryTurnTranslationDriftClassification(t *testing.T) {
	for _, direction := range []float64{-1, 1} {
		for _, tc := range []struct {
			name            string
			progress, drift float64
			want            bool
		}{
			{"new bearing", .212, .107, true},
			{"small bearing", .138, .106, true},
			{"wrong way", -.09, .11, false},
			{"small wrong way", -.01, .11, false},
			{"small overshoot", math.Pi/6 + .01, .11, false},
			{"overshoot", math.Pi/6 + lookStopMargin + .01, .11, false},
			{"no progress within margin", .01, .07, false},
		} {
			t.Run(tc.name+map[float64]string{-1: "/right", 1: "/left"}[direction], func(t *testing.T) {
				r, commands := discoveryTurnFixture(direction, time.Now())
				r.commandSequence = 1
				r.observed.Pose.Position.X = tc.drift
				r.observed.Pose.Yaw = math.Remainder(r.discoveryMove.startYaw+direction*tc.progress, 2*math.Pi)
				r.stepLocked(time.Now())
				s := r.Status()
				if s.Moving || s.MotionRecoveryAllowed || s.DiscoveryState != 3 || s.DiscoveryDiagnostics == nil || s.DiscoveryDiagnostics.DriftStop != tc.want || s.StopUnconfirmed {
					t.Fatalf("changed turn Stop/classification: %+v", s)
				}
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("classification sent movement")
				}
			})
		}
	}
}
