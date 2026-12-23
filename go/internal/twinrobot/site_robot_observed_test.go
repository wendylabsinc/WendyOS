package twinrobot

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func g1ObservationProfile() ObservationRobotProfile {
	return ObservationRobotProfile{BodyEnvelope: sitenav.BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}, WalkSpeed: .32, TurnSpeed: .2, MinHeight: .5, MaxHeight: 1.1}
}

func TestObservationProfilePreservesWatchdogsAndUsesExplicitRates(t *testing.T) {
	r, commands := readySiteRobot()
	profile := g1ObservationProfile()
	r.observationProfile = &profile
	if err := r.Look(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if got := commands.commands[len(commands.commands)-1].Yaw; got != .2 {
		t.Fatalf("yaw=%v, expected explicit G1 rate", got)
	}
	if r.lookTimeBudget() <= 8*time.Second || r.lookTimeBudget() > 20*time.Second {
		t.Fatal("turn budget is not derived from the slower rate", r.lookTimeBudget())
	}
	r.started = time.Now().Add(-9 * time.Second)
	r.stepLocked(time.Now())
	if !r.moving {
		t.Fatal("old Go2 overall budget truncated the slower turn")
	}
	r.lookTurn.progressAt = time.Now().Add(-2100 * time.Millisecond)
	r.stepLocked(time.Now())
	if r.moving || r.lookState != 3 || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("G1 profile weakened no-progress stop")
	}

	r, commands = readySiteRobot()
	r.observationProfile = &profile
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if got := commands.commands[len(commands.commands)-1].Forward; got != .32 {
		t.Fatalf("forward=%v, expected explicit G1 rate", got)
	}
}

func TestObservationTransportDoesNotRenewAuthorityOrInventFloor(t *testing.T) {
	var commands []ObservationMotionCommand
	r, err := NewObservationRobot(context.Background(), g1ObservationProfile(), func(_ context.Context, c ObservationMotionCommand) error { commands = append(commands, c); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	now := time.Now()
	r.mu.Lock()
	r.heartbeat = now.Add(-time.Second)
	r.mu.Unlock()
	pose := sitenav.Pose{Height: .8, Received: now, Captured: now}
	// Sparse wall-only observations cannot be reinterpreted as clear floor.
	if err := r.ReceiveObservation(pose, 1, []sitenav.Vertex{{X: 1, Y: 1, Z: 1}}); err == nil {
		t.Fatal("unobserved floor became navigable")
	}
	if r.Status().Ready {
		t.Fatal("wall-only observations authorized navigation")
	}
	if err := r.Look(1, 1); err == nil {
		t.Fatal("sensor delivery restored expired operator authority")
	}
	if len(commands) != 0 {
		t.Fatal("sensor ingestion or rejected order issued motion")
	}
}

func TestObservationTransportRejectsProfileAndFailedStop(t *testing.T) {
	for _, mutate := range []func(*ObservationRobotProfile){
		func(p *ObservationRobotProfile) { p.HalfWidth = .1 },
		func(p *ObservationRobotProfile) { p.TurnSpeed = 1 },
		func(p *ObservationRobotProfile) { p.WalkSpeed = math.NaN() },
		func(p *ObservationRobotProfile) { p.MaxHeight = 2 },
	} {
		profile := g1ObservationProfile()
		mutate(&profile)
		if _, err := NewObservationRobot(context.Background(), profile, func(context.Context, ObservationMotionCommand) error { return nil }); err == nil {
			t.Fatal("accepted invalid robot profile")
		}
	}
	r, err := NewObservationRobot(context.Background(), g1ObservationProfile(), func(context.Context, ObservationMotionCommand) error { return errors.New("STOP not acknowledged") })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Stop(1)
	if err := r.Look(2, 1); err == nil || !r.stopUnconfirmed {
		t.Fatal("failed STOP allowed a new turn")
	}
}
