package twinrobot

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func admissionRobot(t *testing.T, yawRate float64) (*SiteRobot, *robotCommands) {
	t.Helper()
	r, commands := trackingRobot()
	r.observed.Grid = measuredTrackingGrid(t)
	now := time.Now()
	p := sitenav.Pose{Height: .8, Captured: now, Received: now}
	previous := p
	previous.Captured, previous.Received = now.Add(-50*time.Millisecond), now.Add(-50*time.Millisecond)
	previous.Yaw = -yawRate * .05
	r.observed.Pose, r.observed.CloudAt, r.heartbeat = p, now, now
	r.poseHistory = []sitenav.Pose{previous, p}
	return r, commands
}

func TestG1AdmissionRejectsCoupledClearanceBeforeCountingOrStarting(t *testing.T) {
	r, commands := admissionRobot(t, .6)
	// Straight translation fits. Measured yaw momentum needs room outside
	// that fixed-heading path, even at the smallest candidate command.
	r.observed.Grid.Obstacles[sitenav.Cell{X: 0, Y: 5}] = true
	p := r.observed.Pose
	history := discoveryHistory{root: 1, epoch: r.poseEpoch, visited: []sitenav.Point{p.Position}}
	move, err := planDiscoveryView(r.observed.Grid, p, history, r.turningSpeed(), nil, nil)
	if err != nil || move == nil || move.turning || move.sidestep != 0 {
		t.Fatalf("fixture did not admit a fixed-heading path: %+v %v", move, err)
	}
	r.discoveryHistory = history
	r.motionFailure, r.message, r.discoveryState = "prior failure", "prior failure", 3
	diagnostic := &G1TrackingDiagnostics{CommandSequence: 99}
	r.g1TrackingDiagnostics = diagnostic
	err = r.DiscoveryStep(1, 1)
	if !errors.Is(err, ErrDiscoveryBlocked) {
		t.Fatalf("clearance was not a blocked plan: %v", err)
	}
	if r.moving || r.discoveryMove != nil || len(commands.commands) != 0 || !reflect.DeepEqual(r.discoveryHistory, history) {
		t.Fatalf("blocked admission moved or counted a leg: %+v", r.discoveryHistory)
	}
	if r.commandSequence != 1 || r.g1TrackingDiagnostics != diagnostic || r.motionFailure != "prior failure" || r.message != "prior failure" || r.discoveryState != 3 {
		t.Fatal("admission changed prior diagnostics/faults or failed to consume the order")
	}
	if err := r.DiscoveryStep(1, 1); err == nil || errors.Is(err, ErrDiscoveryBlocked) {
		t.Fatal("a consumed order was retried")
	}
}

func TestG1AdmissionDoesNotCommitOrClearEvaluationState(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		r, commands := admissionRobot(t, 0)
		if blocked {
			r.observed.Grid.Obstacles[sitenav.Cell{}] = true
		}
		pending := &g1TrackingBounds{Primary: .2}
		move := discoveryMove{tracking: g1DiscoveryTracking{capture: r.poseHistory[0].Captured, pending: pending}}
		before := move
		diagnostic := &G1TrackingDiagnostics{CommandSequence: 77}
		r.g1TrackingDiagnostics, r.motionFailure = diagnostic, "retained failure"
		err := r.preflightG1DiscoveryLocked(&move)
		if errors.Is(err, ErrDiscoveryBlocked) != blocked || (!blocked && err != nil) {
			t.Fatalf("blocked=%v: %v", blocked, err)
		}
		if !reflect.DeepEqual(move, before) || move.tracking.pending != pending || *pending != (g1TrackingBounds{Primary: .2}) || r.g1TrackingDiagnostics != diagnostic || r.motionFailure != "retained failure" || len(commands.commands) != 0 {
			t.Fatal("read-only admission committed candidate, capture, or diagnostic state")
		}
	}
}

func TestG1AdmissionKeepsObservationAndProfileErrorsDistinct(t *testing.T) {
	for _, name := range []string{"missing", "single", "duplicate", "gap", "backwards", "stale capture", "stale receipt", "old cloud", "profile"} {
		t.Run(name, func(t *testing.T) {
			r, commands := admissionRobot(t, 0)
			move := &discoveryMove{}
			switch name {
			case "missing":
				r.poseHistory = nil
			case "single":
				r.poseHistory = r.poseHistory[1:]
			case "duplicate":
				r.poseHistory[0] = r.poseHistory[1]
			case "gap":
				r.poseHistory[0].Captured = r.observed.Pose.Captured.Add(-101 * time.Millisecond)
			case "backwards":
				move.tracking.capture = r.observed.Pose.Captured.Add(time.Millisecond)
			case "stale capture":
				r.observed.Pose.Captured = time.Now().Add(-101 * time.Millisecond)
			case "stale receipt":
				r.observed.Pose.Received = time.Now().Add(-101 * time.Millisecond)
			case "old cloud":
				r.observed.CloudAt = time.Now().Add(-time.Second)
			case "profile":
				r.observationProfile.LateralSpeed = -1
			}
			err := r.preflightG1DiscoveryLocked(move)
			if err == nil || errors.Is(err, ErrDiscoveryBlocked) || len(commands.commands) != 0 || r.moving {
				t.Fatalf("non-clearance failure reclassified or admitted: %v", err)
			}
			if name == "old cloud" && !errors.Is(err, ErrObservationUnavailable) {
				t.Fatalf("lost existing observation readiness classification: %v", err)
			}
		})
	}
}

func TestG1AdmissionDoesNotRetryUnsupportedSweepBounds(t *testing.T) {
	for _, name := range []string{"measured forward", "measured reverse", "measured cross", "measured yaw", "retained", "invalid body", "derived margin"} {
		t.Run(name, func(t *testing.T) {
			velocity := [3]float64{}
			switch name {
			case "measured forward":
				velocity[0] = .7
			case "measured reverse":
				velocity[0] = -.7
			case "measured cross":
				velocity[1] = .7
			case "measured yaw":
				velocity[2] = .81
			}
			r, move, pose, now := velocityFixture(t, velocity)
			switch name {
			case "retained":
				move.tracking.peakReverse = .7
			case "invalid body":
				r.observationProfile.HalfWidth = 0
			case "derived margin":
				// These input bounds are individually valid, but the derived
				// padding exceeds the grid API's supported one-metre margin.
				r.observationProfile.HalfLength, r.observationProfile.HalfWidth = 2, 2
				move.tracking.peakPrimary, move.tracking.peakCross, move.tracking.peakYaw = .65, .65, .79
				if !g1TrackingSweepValid(pose, r.observationProfile.BodyEnvelope, .65, .65, .79, 0) {
					t.Fatal("fixture does not reach nested margin validation")
				}
			}
			diagnostic := &G1TrackingDiagnostics{CommandSequence: 11}
			r.g1TrackingDiagnostics = diagnostic
			if err := r.preflightG1DiscoveryLocked(move); err == nil || errors.Is(err, ErrDiscoveryBlocked) || r.g1TrackingDiagnostics != diagnostic {
				t.Fatalf("unsupported sweep became retryable or changed diagnostics: %v", err)
			}
			// The active execution wrapper must retain its prior failure
			// diagnostics even though admission cannot retry this error.
			_, _, _, err := r.g1DiscoveryCommandLocked(now, pose, move, .32)
			d := r.g1TrackingDiagnostics
			if err == nil || d == nil || d == diagnostic || len(d.Candidates) != 4 {
				t.Fatalf("unsupported active sweep lost failure evidence: %v %+v", err, d)
			}
		})
	}
}

func TestG1AdmissionUsesFreshPostPlannerClock(t *testing.T) {
	for _, lease := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r, commands := admissionRobot(t, 0)
			entry := time.Now()
			if lease {
				r.heartbeat = entry.Add(-550 * time.Millisecond)
			}
			if err := r.discoveryReadinessLocked(entry); err != nil {
				t.Fatal(err)
			}
			// Simulate elapsed planning time while the same accepted inputs
			// remain locked. Neither old entry time can authorize admission.
			delay := 101 * time.Millisecond
			if lease {
				delay = 60 * time.Millisecond
			}
			time.Sleep(delay)
			err := r.preflightG1DiscoveryLocked(&discoveryMove{})
			if err == nil || errors.Is(err, ErrDiscoveryBlocked) || errors.Is(err, ErrOperatorLease) != lease || len(commands.commands) != 0 {
				t.Fatalf("stale planning entry authorized a leg: %v", err)
			}
		})
	}
}

func TestG1AdmissionRetainsAuthorityBarriers(t *testing.T) {
	for _, name := range []string{"expired", "cancelled", "closed", "unconfirmed stop", "superseded"} {
		t.Run(name, func(t *testing.T) {
			r, commands := admissionRobot(t, 0)
			sequence := uint64(1)
			switch name {
			case "expired":
				r.heartbeat = time.Now().Add(-601 * time.Millisecond)
			case "cancelled":
				ctx, cancel := context.WithCancel(context.Background())
				r.ctx = ctx
				cancel()
			case "closed":
				r.closed = true
			case "unconfirmed stop":
				r.stopUnconfirmed = true
			case "superseded":
				r.Stop(2)
			}
			before := len(commands.commands)
			err := r.DiscoveryStep(sequence, 1)
			if err == nil || errors.Is(err, ErrDiscoveryBlocked) || r.moving || r.discoveryMove != nil || r.discoveryHistory.starts != 0 || len(commands.commands) != before {
				t.Fatalf("authority barrier bypassed: %v", err)
			}
		})
	}
}

func TestG1AdmissionCannotAuthorizeLaterFailedExecution(t *testing.T) {
	for _, afterACK := range []bool{false, true} {
		for _, failure := range []string{"ordinary clearance", "coupled clearance", "stale"} {
			r, commands := admissionRobot(t, 0)
			if err := r.DiscoveryStep(1, 1); err != nil {
				t.Fatal(err)
			}
			move := r.discoveryMove
			if move.tracking.pending != nil || !move.tracking.capture.IsZero() || move.tracking.bounds() != (g1TrackingBounds{}) {
				t.Fatal("successful admission cached control state")
			}
			if afterACK {
				r.stepDiscoveryLocked(time.Now())
				if len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || move.tracking.acceptedAt.IsZero() {
					t.Fatal("fixture did not acknowledge the first command")
				}
			}
			now := time.Now()
			switch failure {
			case "stale":
				now = r.observed.Pose.Captured.Add(101 * time.Millisecond)
			case "ordinary clearance":
				r.observed.Grid.Obstacles[sitenav.Cell{}] = true
			case "coupled clearance":
				// Fresh accepted motion after admission adds yaw momentum.
				// The fixed-heading path remains clear; the coupled stopping
				// envelope must be calculated again from these new inputs.
				now = r.observed.Pose.Captured.Add(50 * time.Millisecond)
				p := r.observed.Pose
				p.Yaw, p.Captured, p.Received = .03, now, now
				r.poseHistory = append(r.poseHistory, p)
				r.observed.Pose = p
				r.observed.Grid.Obstacles[sitenav.Cell{X: 0, Y: 5}] = true
				leg := sitenav.Departure{Position: move.origin, Yaw: move.yaw}
				if err := discoveryLegClearance(r.observed.Grid, p, move.target, p.Yaw, r.walkingSpeed(), leg, nil); err != nil {
					t.Fatalf("fixture blocked ordinary clearance: %v", err)
				}
			}
			r.stepDiscoveryLocked(now)
			if r.moving || r.discoveryMove != nil || r.discoveryHistory.starts != 1 || len(commands.commands) == 0 || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatalf("execution failure became a retry: ACK=%v failure=%s %s", afterACK, failure, r.message)
			}
			if failure == "coupled clearance" {
				d := r.g1TrackingDiagnostics
				if d == nil || r.motionRecoveryAllowed || len(d.Candidates) != 4 {
					t.Fatal("coupled execution failure lost its terminal Stop and fresh diagnostics")
				}
				for _, candidate := range d.Candidates {
					if candidate.Blocker.Occupied == nil && candidate.Blocker.MissingFloor == nil {
						t.Fatal("coupled fixture failed validation instead of measured clearance")
					}
				}
			}
			count := len(commands.commands)
			r.stepLockedForTest()
			if len(commands.commands) != count {
				t.Fatal("a stopped leg resumed")
			}
		}
	}
}

func TestG1AdmissionChecksBothSidestepDirections(t *testing.T) {
	for _, side := range []int{-1, 1} {
		r, commands := admissionRobot(t, .6)
		move := discoveryMove{sidestep: side}
		if err := r.preflightG1DiscoveryLocked(&move); err != nil {
			t.Fatalf("open sidestep rejected: %v", err)
		}
		// Measured rotation expands across body X for either lateral sign.
		r.observed.Grid.Obstacles[sitenav.Cell{X: 5, Y: 0}] = true
		if err := r.preflightG1DiscoveryLocked(&move); !errors.Is(err, ErrDiscoveryBlocked) {
			t.Fatalf("side %d omitted coupled clearance: %v", side, err)
		}
		if len(commands.commands) != 0 || move.tracking.pending != nil || !move.tracking.capture.IsZero() {
			t.Fatal("sidestep admission changed execution state")
		}
	}
}

func TestG1AdmissionDoesNotChangeOtherMotionPaths(t *testing.T) {
	for _, name := range []string{"legacy", "turn", "escape", "backtrack", "reverse"} {
		r, commands := admissionRobot(t, 0)
		move := &discoveryMove{}
		switch name {
		case "legacy":
			r.observationProfile.G1Tracking = false
		case "turn":
			move.turning = true
		case "escape":
			move.escape = &sitenav.TranslationDeparture{}
		case "backtrack":
			move.backtrack = true
		case "reverse":
			move.relativeSpeed = -.2
		}
		r.poseHistory = nil
		if err := r.preflightG1DiscoveryLocked(move); err != nil || len(commands.commands) != 0 {
			t.Fatalf("new admission changed %s behavior: %v", name, err)
		}
	}
}
