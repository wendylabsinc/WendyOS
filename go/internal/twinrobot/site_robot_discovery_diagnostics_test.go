package twinrobot

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"testing"
	"time"
)

func TestDiscoveryDiagnosticsObserveWithoutChangingMotion(t *testing.T) {
	r, commands := readySiteRobot()
	now := time.Now()
	move := &discoveryMove{origin: sitenav.Point{X: 2, Y: 3}, target: sitenav.Point{X: 2, Y: 3.4}, yaw: math.Pi / 2}
	r.discoveryMove = move
	r.observed.Pose = sitenav.Pose{Position: sitenav.Point{X: 1.97, Y: 3.02}, Yaw: math.Pi/2 + .04, Captured: now, Received: now}
	before := len(commands.commands)
	r.captureDiscoveryDiagnosticsLocked(now, "")
	d := r.discoveryDiagnostics
	if d == nil || math.Abs(d.ProgressMetres-.02) > 1e-10 || math.Abs(d.LateralMetres-.03) > 1e-10 || math.Abs(d.HeadingErrorRadians-.04) > 1e-10 {
		t.Fatalf("wrong diagnostic: %+v", d)
	}
	if r.discoveryMove != move || len(commands.commands) != before || d.CapturedUnixNanos != now.UnixNano() {
		t.Fatal("diagnostic changed motion or timestamp")
	}
	r.captureDiscoveryDiagnosticsLocked(now, "test guard")
	r.discoveryMove = nil
	d = r.discoveryDiagnostics
	if d.Phase != "stopped" || d.GuardReason != "test guard" || d.Origin.X != 2 || d.Target.Y != 3.4 {
		t.Fatalf("lost terminal sample: %+v", d)
	}
}

func TestDiscoveryDiagnosticsRetainExactDriftStop(t *testing.T) {
	r, commands := readySiteRobot()
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	move := r.discoveryMove
	now := time.Now()
	r.observed.Pose.Position = sitenav.Point{X: move.origin.X - math.Sin(move.yaw)*.061, Y: move.origin.Y + math.Cos(move.yaw)*.061}
	r.observed.Pose.Captured = now
	r.stepDiscoveryLocked(now)
	if r.moving || r.discoveryMove != nil || len(commands.commands) == 0 {
		t.Fatal("standard drift stop changed")
	}
	d := r.discoveryDiagnostics
	if d == nil || d.Phase != "stopped" || d.LateralMetres < .0609 || d.GuardReason != r.message || d.CapturedUnixNanos != now.UnixNano() {
		t.Fatalf("missing guard sample: %+v", d)
	}
	snapshot := r.Status()
	if snapshot.DiscoveryDiagnostics == nil {
		t.Fatal("snapshot omitted diagnostic")
	}
	snapshot.DiscoveryDiagnostics.LateralMetres = 999
	if r.discoveryDiagnostics.LateralMetres == 999 {
		t.Fatal("snapshot aliases controller diagnostic")
	}
}

func TestDiscoveryDriftStopClassificationDoesNotGrantMotion(t *testing.T) {
	for _, test := range []struct {
		name      string
		x, y, yaw float64
		epoch     bool
		want      bool
	}{
		{name: "lateral", x: .1, y: .07, want: true},
		{name: "heading", x: .1, yaw: .11, want: true},
		{name: "reverse", x: -.06},
		{name: "overshoot", x: .51},
		{name: "drift and reverse", x: -.06, y: .07, yaw: .11},
		{name: "drift and overshoot", x: .51, yaw: .11},
		{name: "epoch", x: .1, yaw: .11, epoch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, _ := readySiteRobot()
			r.poseEpoch = 7
			if err := r.DiscoveryStep(1, 1); err != nil {
				t.Fatal(err)
			}
			r.observed.Pose.Position = sitenav.Point{X: test.x, Y: test.y}
			r.observed.Pose.Yaw = test.yaw
			if test.epoch {
				r.poseEpoch++
			}
			r.stepLocked(time.Now())
			s := r.Status()
			if s.DiscoveryDiagnostics == nil || s.DiscoveryDiagnostics.DriftStop != test.want || s.Moving || s.MotionRecoveryAllowed || s.DiscoveryState != 3 || s.StopUnconfirmed {
				t.Fatalf("incorrect classification or changed Stop: %+v", s)
			}
			if s.DiscoveryDiagnostics.CommandSequence != 1 || s.CommandSequence != 1 {
				t.Fatal("stop diagnostic was not bound to the stopped command")
			}
			r.Stop(2)
			s = r.Status()
			if s.CommandSequence != 2 || s.DiscoveryDiagnostics.CommandSequence != 1 || s.DiscoveryDiagnostics.DriftStop != test.want {
				t.Fatal("operator Stop did not supersede the retained diagnostic")
			}
		})
	}
}
