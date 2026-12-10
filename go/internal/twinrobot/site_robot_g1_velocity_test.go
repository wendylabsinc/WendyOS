package twinrobot

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func velocityFixture(t *testing.T, velocity [3]float64) (*SiteRobot, *discoveryMove, sitenav.Pose, time.Time) {
	t.Helper()
	r, _ := trackingRobot()
	r.observed.Grid = measuredTrackingGrid(t)
	now := time.Now()
	pose := sitenav.Pose{Height: .8, Captured: now, Received: now}
	before := pose
	before.Captured, before.Received = now.Add(-50*time.Millisecond), now.Add(-50*time.Millisecond)
	before.Position = sitenav.Point{X: -velocity[0] * .05, Y: -velocity[1] * .05}
	before.Yaw = -velocity[2] * .05
	r.observed.Pose, r.observed.CloudAt = pose, now
	r.poseHistory = []sitenav.Pose{before, pose}
	return r, &discoveryMove{}, pose, now
}

func TestG1VelocityIntervalBoundsDoNotCancelOppositeMomentum(t *testing.T) {
	r, move, p, now := velocityFixture(t, [3]float64{})
	middle := p
	middle.Captured, middle.Received = now.Add(-25*time.Millisecond), now.Add(-25*time.Millisecond)
	middle.Position.X = .01
	r.poseHistory = []sitenav.Pose{r.poseHistory[0], middle, p}
	r.observed.Grid.Obstacles[sitenav.Cell{X: -7, Y: 0}] = true
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.08, 0, 0}); err == nil {
		t.Fatal("zero average erased actual reverse momentum")
	}
	d := r.g1TrackingDiagnostics
	if d == nil || d.Measured[0] != 0 || d.MeasuredBounds.Primary < .399 || d.MeasuredBounds.Reverse < .399 {
		t.Fatalf("missing interval evidence: %+v", d)
	}
}

func TestG1TrackingCommitsBoundsOnlyAfterMoveAcknowledgment(t *testing.T) {
	for _, fail := range []bool{false, true} {
		r, commands := trackingRobot()
		r.observed.Grid = measuredTrackingGrid(t)
		now := time.Now()
		pose := sitenav.Pose{Height: .8, Captured: now, Received: now}
		before := pose
		before.Captured, before.Received = now.Add(-50*time.Millisecond), now.Add(-50*time.Millisecond)
		r.observed.Pose, r.observed.CloudAt, r.heartbeat = pose, now, now
		r.poseHistory = []sitenav.Pose{before, pose}
		if err := r.DiscoveryStep(1, 1); err != nil {
			t.Fatal(err)
		}
		move := r.discoveryMove
		if fail {
			commands.moveError = errors.New("test command rejected")
		}
		r.stepDiscoveryLocked(now)
		if fail && move.tracking.bounds() != (g1TrackingBounds{}) {
			t.Fatal("rejected command committed stopping history")
		}
		if !fail && (move.tracking.peakPrimary == 0 || move.tracking.acceptedAt.IsZero() || move.tracking.pending != nil) {
			t.Fatal("acknowledged command did not commit bounds")
		}
	}
}

func TestG1VelocitySelectorSlowsWholeCommandWithoutPoisoningPeaks(t *testing.T) {
	for _, command := range [][3]float64{{.32, 0, 0}, {.32, .08, .04}} {
		r, move, p, now := velocityFixture(t, [3]float64{})
		// This cell is beyond the current body, but inside the full-speed
		// stopping envelope. Slower safe commands preserve the same direction.
		r.observed.Grid.Obstacles[sitenav.Cell{X: 6, Y: 0}] = true
		f, l, y, err := r.selectG1TrackingVelocity(now, p, move, command)
		if err != nil {
			t.Fatalf("known slower corridor rejected: %v", err)
		}
		scale := f / command[0]
		if scale >= 1 || scale < .25 || l != command[1]*scale || y != command[2]*scale {
			t.Fatalf("changed correction direction or failed to slow: %v %v %v", f, l, y)
		}
		if move.tracking.bounds() != (g1TrackingBounds{}) || move.tracking.pending == nil {
			t.Fatal("an unacknowledged candidate changed accepted history")
		}
		move.tracking.acceptVelocity(now)
		if move.tracking.peakPrimary != math.Abs(f) || move.tracking.peakCross != math.Abs(l) || move.tracking.peakYaw != math.Abs(y) || move.tracking.peakPrimary >= command[0] {
			t.Fatal("rejected full-speed candidate poisoned the accepted bounds")
		}
		if r.g1TrackingDiagnostics != nil {
			t.Fatal("successful tick retained a large failure grid")
		}
	}
}

func TestG1VelocitySelectorRetainsAcknowledgedHistory(t *testing.T) {
	r, move, p, now := velocityFixture(t, [3]float64{})
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.32, 0, 0}); err != nil {
		t.Fatal(err)
	}
	move.tracking.capture = p.Captured
	move.tracking.acceptVelocity(now)
	r.observed.Grid.Obstacles[sitenav.Cell{X: 6, Y: 0}] = true
	before := move.tracking.bounds()
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.08, 0, 0}); err == nil {
		t.Fatal("small request erased stopping history")
	}
	if move.tracking.bounds() != before || move.tracking.pending != nil {
		t.Fatal("failed candidates changed retained history")
	}
	d := r.Status().G1TrackingDiagnostics
	if d == nil || len(d.Candidates) != 4 || d.Accepted.Primary != .32 || d.AcceptedAtNanos != now.UnixNano() || d.CloudCapturedNanos != now.UnixNano() || d.GridClipped || len(d.Grid.Rows) == 0 {
		t.Fatalf("missing bounded guard evidence: %+v", d)
	}
	for _, candidate := range d.Candidates {
		if candidate.Clear || candidate.Bounds.Primary != .32 || candidate.Blocker.Occupied == nil {
			t.Fatal("candidate ignored acknowledged stopping bounds")
		}
	}
	d.Grid.Rows[0] = "changed"
	d.Candidates[0].Blocker.Occupied.X = 999
	if r.g1TrackingDiagnostics.Grid.Rows[0] == "changed" || r.g1TrackingDiagnostics.Candidates[0].Blocker.Occupied.X == 999 {
		t.Fatal("snapshot aliases retained failure evidence")
	}
}

func TestG1VelocitySelectorBoundsMeasuredMomentumInBothDirections(t *testing.T) {
	for _, side := range []int{0, -1, 1} {
		for _, sign := range []float64{-1, 1} {
			v, command := [3]float64{sign * .4, 0, 0}, [3]float64{.08, 0, 0}
			blocked := sitenav.Cell{X: 6, Y: 0}
			if sign < 0 {
				blocked.X = -7
			}
			if side != 0 {
				v, command = [3]float64{0, float64(side) * sign * .4, 0}, [3]float64{0, float64(side) * .075, 0}
				blocked = sitenav.Cell{X: 0, Y: 6}
				if float64(side)*sign < 0 {
					blocked.Y = -7
				}
			}
			r, move, p, now := velocityFixture(t, v)
			move.sidestep = side
			r.observed.Grid.Obstacles[blocked] = true
			if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, command); err == nil {
				t.Fatalf("momentum ignored for side%d sign%v", side, sign)
			}
			d := r.g1TrackingDiagnostics
			if d == nil {
				t.Fatal("missing measured momentum evidence")
			}
			for _, candidate := range d.Candidates {
				if sign > 0 && candidate.Bounds.Primary < .399 || sign < 0 && (candidate.Bounds.Reverse < .399 || !candidate.Reverse) {
					t.Fatalf("wrong signed momentum bound: %+v", candidate)
				}
			}
		}
	}
}

func TestG1VelocitySelectorKeepsReverseAndCrossMomentumHistory(t *testing.T) {
	r, move, p, now := velocityFixture(t, [3]float64{-.25, .2, 0})
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.08, -.05, 0}); err != nil {
		t.Fatal(err)
	}
	move.tracking.acceptVelocity(now)
	if move.tracking.peakReverse < .249 || move.tracking.peakCross < .199 {
		t.Fatal("measured velocity was not retained")
	}
	// Later quiet measurements do not decay the history or turn an unseen
	// braking path into a clear one.
	r.poseHistory[0].Position = p.Position
	r.observed.Grid.Obstacles[sitenav.Cell{X: -6, Y: 0}] = true
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.08, 0, 0}); err == nil {
		t.Fatal("quiet pose erased prior reverse momentum")
	}
}

func TestG1VelocitySelectorCannotCreepThroughMissingFloorOrUnknownVelocity(t *testing.T) {
	r, move, p, now := velocityFixture(t, [3]float64{})
	delete(r.observed.Grid.Floor, sitenav.Cell{})
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.32, 0, 0}); err == nil {
		t.Fatal("slow command bypassed unknown floor")
	}
	for _, candidate := range r.g1TrackingDiagnostics.Candidates {
		if candidate.Blocker.MissingFloor == nil {
			t.Fatal("missing-floor evidence was lost")
		}
	}
	r, move, p, now = velocityFixture(t, [3]float64{})
	r.poseHistory = []sitenav.Pose{p}
	if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, [3]float64{.32, 0, 0}); err == nil || move.tracking.pending != nil {
		t.Fatal("unknown body velocity accepted as zero")
	}
}

func TestG1VelocitySelectorNeverScalesInvalidCommandsIntoRange(t *testing.T) {
	for _, request := range [][3]float64{{.33, 0, 0}, {0, .31, 0}, {0, 0, .81}, {math.NaN(), 0, 0}} {
		r, move, p, now := velocityFixture(t, [3]float64{})
		if _, _, _, err := r.selectG1TrackingVelocity(now, p, move, request); err == nil {
			t.Fatalf("out-of-profile request accepted: %v", request)
		}
	}
}

func TestG1FailureDiagnosticFitsTraceBudgetWithExplicitClipping(t *testing.T) {
	d := &G1TrackingDiagnostics{SerializedLimitBytes: 64 * 1024, GridOriginalVoxels: 4096, GridRadius: 6}
	for i := 0; i < 121; i++ {
		d.Grid.Rows = append(d.Grid.Rows, strings.Repeat("f", 121))
	}
	for i := 0; i < 4096; i++ {
		d.Grid.Voxels = append(d.Grid.Voxels, sitenav.HazardFootprint{Position: sitenav.Point{X: float64(i) / 3, Y: float64(i) / 7}, Size: .05000000000000001, HeightAboveFloorMetres: .12345678901234567})
	}
	boundTrackingDiagnostic(d)
	encoded, err := json.Marshal(d)
	if err != nil || len(encoded) > 64*1024 || !d.GridClipped || len(d.Grid.Voxels) == 4096 || d.GridOriginalVoxels != 4096 {
		t.Fatalf("unbounded or silently partial diagnostic: bytes=%d error=%v", len(encoded), err)
	}
}
