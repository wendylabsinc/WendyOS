package twinrobot

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func trackingProfile() ObservationRobotProfile {
	p := g1ObservationProfile()
	p.G1Tracking, p.LateralSpeed, p.TurnSpeed = true, .3, .8
	return p
}

func trackingRobot() (*SiteRobot, *robotCommands) {
	r, commands := readySiteRobot()
	profile := trackingProfile()
	r.observationProfile = &profile
	r.observed.Body = profile.BodyEnvelope
	r.observed.Pose.Height = .8
	previous := r.observed.Pose
	previous.Captured = previous.Captured.Add(-50 * time.Millisecond)
	previous.Received = previous.Received.Add(-50 * time.Millisecond)
	r.poseHistory = []sitenav.Pose{previous, r.observed.Pose}
	return r, commands
}

func TestG1TrackingIsExplicitAndPreservesLegacyTiming(t *testing.T) {
	r, _ := readySiteRobot()
	if r.controlInterval() != 100*time.Millisecond {
		t.Fatal("changed Go2 cadence")
	}
	profile := g1ObservationProfile()
	r.observationProfile = &profile
	if r.controlInterval() != 100*time.Millisecond {
		t.Fatal("enabled tracking without capability")
	}
	profile.G1Tracking, profile.LateralSpeed = true, .3
	if r.controlInterval() != 50*time.Millisecond {
		t.Fatal("G1 feedback lacks 50ms cadence")
	}
	for _, p := range []ObservationRobotProfile{
		func() ObservationRobotProfile { p := profile; p.LateralSpeed = 0; return p }(),
		func() ObservationRobotProfile { p := profile; p.LateralSpeed = .301; return p }(),
		func() ObservationRobotProfile { p := profile; p.LateralSpeed = math.NaN(); return p }(),
		func() ObservationRobotProfile { p := profile; p.G1Tracking = false; return p }(),
	} {
		if p.validate() == nil {
			t.Fatalf("accepted invalid capability %+v", p)
		}
	}
}

func TestG1TypedLateralCommandRequiresCapability(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		profile := g1ObservationProfile()
		if enabled {
			profile = trackingProfile()
		}
		var got []ObservationMotionCommand
		r, err := NewObservationRobot(context.Background(), profile, func(_ context.Context, c ObservationMotionCommand) error { got = append(got, c); return nil })
		if err != nil {
			t.Fatal(err)
		}
		err = r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .32, -.2, .1)
		if enabled {
			if err != nil || len(got) != 1 || got[0].Lateral != -.2 || got[0].LeaseMilliseconds != 200 {
				t.Fatalf("wrong axes/lease: %+v %v", got, err)
			}
			if err := r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .32, .31, 0); err == nil {
				t.Fatal("lateral profile limit ignored")
			}
		} else if err == nil || len(got) != 0 {
			t.Fatal("legacy profile issued lateral move")
		}
		r.Close()
	}
}

func TestG1FeedbackUsesFixedOdometryLegAndMeasuredCaptureInterval(t *testing.T) {
	for _, heading := range []float64{0, math.Pi / 2, -math.Pi + .03} {
		r, _ := trackingRobot()
		now := time.Now()
		origin := sitenav.Point{X: .2, Y: .2}
		move := &discoveryMove{origin: origin, yaw: heading}
		pose := sitenav.Pose{Position: origin, Yaw: heading, Received: now, Captured: now}
		stationary := pose
		stationary.Captured, stationary.Received = now.Add(-50*time.Millisecond), now.Add(-50*time.Millisecond)
		r.poseHistory = []sitenav.Pose{stationary, pose}
		f, l, y, err := r.g1DiscoveryCommandLocked(now, pose, move, .32)
		if err != nil || f != .32 || l != 0 || y != 0 {
			t.Fatalf("initial: %v %v %v %v", f, l, y, err)
		}
		now = now.Add(50 * time.Millisecond)
		pose.Position = sitenav.Point{X: origin.X - .01*math.Sin(heading), Y: origin.Y + .01*math.Cos(heading)}
		pose.Yaw = heading + .02
		pose.Received, pose.Captured = now, now
		r.poseHistory = append(r.poseHistory, pose)
		f, l, y, err = r.g1DiscoveryCommandLocked(now, pose, move, .32)
		if err != nil || math.Abs(l+.26) > 1e-8 || math.Abs(y+.08) > 1e-8 || move.origin != origin || move.yaw != heading {
			t.Fatalf("frame/derivative/origin: %v %v %v %v %+v", f, l, y, err, move)
		}
		// A repeated control tick must neither divide by zero nor turn the
		// same measured displacement into a new derivative sample.
		_, l2, y2, err := r.g1DiscoveryCommandLocked(now.Add(time.Millisecond), pose, move, .32)
		if err != nil || l2 != l || y2 != y {
			t.Fatalf("duplicate sample changed feedback %v %v %v", l2, y2, err)
		}
	}
}

func TestG1FeedbackStopsOnStalePoseAndUnchangedDriftGuards(t *testing.T) {
	for _, tc := range []struct {
		name          string
		side, heading float64
		age           time.Duration
		reason        string
	}{
		{"side", .061, 0, 0, "lateral drift"},
		{"heading", 0, .101, 0, "heading drift"},
		{"stale", 0, 0, 101 * time.Millisecond, "within 100 ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, commands := trackingRobot()
			if err := r.DiscoveryStep(1, 1); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			move := r.discoveryMove
			r.observed.Pose.Position.Y = tc.side
			r.observed.Pose.Yaw = move.yaw + tc.heading
			r.observed.Pose.Captured, r.observed.Pose.Received = now.Add(-tc.age), now
			r.stepDiscoveryLocked(now)
			if r.moving || r.discoveryMove != nil || len(commands.commands) == 0 || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || !strings.Contains(r.message, tc.reason) {
				t.Fatalf("guard did not stop: moving=%v reason=%s", r.moving, r.message)
			}
			r.observed.Pose.Captured = now.Add(time.Millisecond)
			r.observed.Pose.Position.Y = 0
			r.observed.Pose.Yaw = 0
			before := len(commands.commands)
			r.stepLockedForTest()
			if len(commands.commands) != before || r.moving {
				t.Fatal("fresh data restored stopped authority")
			}
		})
	}
}

func TestG1CombinedCorrectionRequiresMoreThanStraightClearance(t *testing.T) {
	r, _ := trackingRobot()
	p := r.observed.Pose
	profile := trackingProfile()
	if !g1TrackingClearance(r.observed.Grid, p, profile.BodyEnvelope, .32, .3, .3, 0, nil) {
		t.Fatal("open measured floor rejected")
	}
	// These cells lie beside the straight leg, but within the lateral/rotated
	// stopping envelope. Both missing floor and occupied floor must stop it.
	for _, obstacle := range []bool{false, true} {
		grid := r.observed.Grid
		grid.Floor = map[sitenav.Cell]bool{}
		for cell, v := range r.observed.Grid.Floor {
			grid.Floor[cell] = v
		}
		grid.Obstacles = map[sitenav.Cell]bool{}
		cell := sitenav.Cell{X: 1, Y: 5}
		if obstacle {
			grid.Obstacles[cell] = true
		} else {
			delete(grid.Floor, cell)
		}
		if err := discoveryLegClearance(grid, p, sitenav.Point{X: .4}, 0, .32, sitenav.Departure{Position: p.Position}, nil); err != nil {
			t.Fatalf("fixture does not isolate combined sweep: %v", err)
		}
		if g1TrackingClearance(grid, p, profile.BodyEnvelope, .32, .3, .3, 0, nil) {
			t.Fatalf("unchecked coupled sweep, obstacle=%v", obstacle)
		}
	}
}

func TestIndependentG1OdometryDoesNotRewindOnCloudOrRenewAuthority(t *testing.T) {
	r, _ := trackingRobot()
	r.observed.Pose = sitenav.Pose{}
	r.heartbeat = time.Now().Add(-time.Second)
	heartbeat := r.heartbeat
	now := time.Now()
	older := sitenav.Pose{Height: .8, Captured: now.Add(-40 * time.Millisecond), Received: now.Add(-39 * time.Millisecond)}
	latest := older
	latest.Position.X = .01
	latest.Captured, latest.Received = now.Add(-20*time.Millisecond), now.Add(-19*time.Millisecond)
	if err := r.ReceiveOdometry(older, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.ReceiveOdometry(latest, 1); err != nil {
		t.Fatal(err)
	}
	points := []sitenav.Vertex{}
	for x := -30; x <= 30; x++ {
		for y := -30; y <= 30; y++ {
			points = append(points, sitenav.Vertex{X: float64(x) * .05, Y: float64(y) * .05, Z: 0})
		}
	}
	if err := r.ReceiveCloud(points, older.Captured, now); err != nil {
		t.Fatal(err)
	}
	if r.observed.Pose != latest || r.heartbeat != heartbeat || r.moving {
		t.Fatal("cloud rewound pose or renewed authority")
	}
	if err := r.DiscoveryStep(1, 1); err == nil {
		t.Fatal("sensors restored expired lease")
	}
	if err := r.ReceiveCloud(points, older.Captured, now.Add(time.Millisecond)); err == nil || !r.observed.CloudAt.IsZero() {
		t.Fatal("replayed cloud remained fresh")
	}
	if r.observed.Pose != latest {
		t.Fatal("rejected cloud changed pose")
	}
}

func TestG1TrackingRequiresMeasuredFloor(t *testing.T) {
	r, commands := trackingRobot()
	r.underBodyAllowance = true
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.observed.Pose.Captured, r.observed.Pose.Received = now, now
	r.poseHistory = append(r.poseHistory, r.observed.Pose)
	delete(r.observed.Grid.Floor, sitenav.Cell{X: 0, Y: 0})
	augmented := r.searchGridLocked(r.departure, r.discoveryMove.search)
	if !augmented.Floor[sitenav.Cell{X: 0, Y: 0}] {
		t.Fatal("fixture did not exercise departure allowance")
	}
	if !g1TrackingClearance(augmented, r.observed.Pose, r.observationProfile.BodyEnvelope, .32, 0, 0, 0, nil) {
		t.Fatal("fixture augmented grid is not clear")
	}
	r.stepDiscoveryLocked(now)
	if r.moving || r.discoveryMove != nil || len(commands.commands) == 0 || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || !strings.Contains(r.message, "combined G1 correction") {
		t.Fatalf("departure fill authorized combined correction: moving=%v %s", r.moving, r.message)
	}
}

func TestG1UsesAcceptedPoseCadence(t *testing.T) {
	r, _ := trackingRobot()
	now := time.Now()
	r.poseHistory = nil
	for i := 0; i <= 10; i++ {
		at := now.Add(time.Duration(i-10) * 20 * time.Millisecond)
		r.poseHistory = append(r.poseHistory, sitenav.Pose{Position: sitenav.Point{Y: float64(i) * .002}, Height: .8, Captured: at, Received: at})
	}
	p := r.poseHistory[len(r.poseHistory)-1]
	// The control tick was delayed200ms, but every accepted20ms source pose
	// is present. Rate uses the recent measured window, not the tick interval.
	rate, err := r.g1CrossTrackRate(p, r.poseHistory[0].Captured, math.Pi/2)
	if err != nil || math.Abs(rate-.1) > 1e-8 {
		t.Fatalf("valid source cadence rejected: %v %v", rate, err)
	}
	r.poseHistory = []sitenav.Pose{r.poseHistory[0], p}
	if _, err := r.g1CrossTrackRate(p, r.poseHistory[0].Captured, math.Pi/2); err == nil || !strings.Contains(err.Error(), "capture gap") {
		t.Fatal("fresh final pose hid a real missing source interval", err)
	}
}

func TestG1SideFeedbackUsesSignedBodyAxes(t *testing.T) {
	for _, side := range []int{-1, 1} {
		for _, heading := range []float64{0, math.Pi / 2, -math.Pi / 2} {
			r, _ := trackingRobot()
			now := time.Now()
			move := &discoveryMove{yaw: heading, sidestep: side}
			p := sitenav.Pose{Position: sitenav.Point{X: .01 * math.Cos(heading), Y: .01 * math.Sin(heading)}, Yaw: heading + .02, Height: .8, Captured: now, Received: now}
			before := p
			before.Position = sitenav.Point{}
			before.Captured, before.Received = now.Add(-50*time.Millisecond), now.Add(-50*time.Millisecond)
			r.poseHistory = []sitenav.Pose{before, p}
			forward, lateral, yaw, err := r.g1DiscoveryCommandLocked(now, p, move, .3)
			if err != nil || math.Abs(forward+.26) > 1e-8 || lateral != float64(side)*.3 || math.Abs(yaw+.08) > 1e-8 {
				t.Fatalf("side%d heading%v: axes %v %v %v: %v", side, heading, forward, lateral, yaw, err)
			}
			if move.origin != (sitenav.Point{}) || move.yaw != heading {
				t.Fatal("feedback reset the guarded leg")
			}
		}
	}
}

func measuredTrackingGrid(t *testing.T) sitenav.Grid {
	t.Helper()
	profile := trackingProfile()
	now := time.Now()
	observations := sitenav.Observations{Body: profile.BodyEnvelope}
	p := sitenav.Pose{Height: .8, Captured: now, Received: now}
	if err := observations.ReceivePose(p, 1, .5, 1.1, now); err != nil {
		t.Fatal(err)
	}
	if err := observations.ReceiveCloud(typedFloorPoints(), now, now, now, .05); err != nil {
		t.Fatal(err)
	}
	return observations.Grid
}

func TestG1SideSweepCoversBackCorrections(t *testing.T) {
	for _, side := range []int{-1, 1} {
		for _, yaw := range []float64{0, math.Pi / 2, -math.Pi / 2} {
			grid := measuredTrackingGrid(t)
			p := sitenav.Pose{Yaw: yaw}
			// Negative bodyX lies behind the robot for BOTH sidestep directions.
			// It is outside a pure lateral footprint but inside correction braking.
			x, y := -.6*math.Cos(yaw), -.6*math.Sin(yaw)
			cell := sitenav.Cell{X: int(math.Floor(x / sitenav.CellSize)), Y: int(math.Floor(y / sitenav.CellSize))}
			for _, occupied := range []bool{false, true} {
				testGrid := grid
				testGrid.Floor = map[sitenav.Cell]bool{}
				testGrid.Obstacles = map[sitenav.Cell]bool{}
				for k, v := range grid.Floor {
					testGrid.Floor[k] = v
				}
				if occupied {
					testGrid.Obstacles[cell] = true
				} else {
					delete(testGrid.Floor, cell)
				}
				var cells sitenav.ClearanceCells
				if g1TrackingClearance(testGrid, p, trackingProfile().BodyEnvelope, .3, .3, 0, side, &cells) {
					t.Fatalf("side%d yaw%v missed negative-forward hazard at%v", side, yaw, cell)
				}
				if occupied && cells.Occupied == nil {
					t.Fatal("did not record occupied cell")
				}
				if !occupied && cells.MissingFloor == nil {
					t.Fatal("did not record missing floor")
				}
			}
		}
	}
}

func TestG1BandKeepsPrimaryStoppingBound(t *testing.T) {
	grid := measuredTrackingGrid(t)
	// Cross-axis braking does not add that entire distance to forward travel.
	// This obstacle lies beyond the conservative primary+rotation sweep.
	grid.Obstacles[sitenav.Cell{X: 9, Y: 0}] = true
	if !g1TrackingClearance(grid, sitenav.Pose{}, trackingProfile().BodyEnvelope, .32, .3, 0, 0, nil) {
		t.Fatal("cross braking unnecessarily extended the primary stopping path")
	}
	grid.Obstacles[sitenav.Cell{X: 7, Y: 0}] = true
	if g1TrackingClearance(grid, sitenav.Pose{}, trackingProfile().BodyEnvelope, .32, .3, 0, 0, nil) {
		t.Fatal("primary stopping/body envelope was not checked")
	}
}

func TestG1TransportCarriesAbsoluteExpiry(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		profile := g1ObservationProfile()
		if enabled {
			profile = trackingProfile()
		}
		var got []ObservationMotionCommand
		r, err := NewObservationRobot(context.Background(), profile, func(_ context.Context, c ObservationMotionCommand) error { got = append(got, c); return nil })
		if err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, .3, 0); err != nil {
			t.Fatal(err)
		}
		after := time.Now()
		c := got[0]
		if enabled {
			expiry := time.Unix(0, c.ExpiresUnixNanos)
			if c.LeaseMilliseconds != 200 || expiry.Before(before.Add(200*time.Millisecond)) || expiry.After(after.Add(200*time.Millisecond)) {
				t.Fatalf("wrong absolute G1 expiry: %+v", c)
			}
		} else if c.LeaseMilliseconds != 500 || c.ExpiresUnixNanos != 0 {
			t.Fatal("changed legacy lease", c)
		}
		if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
			t.Fatal(err)
		}
		if got[1].ExpiresUnixNanos != 0 {
			t.Fatal("STOP must not expire")
		}
		r.Close()
	}
}

func TestG1EnvelopeContainsBrakingBody(t *testing.T) {
	body := trackingProfile().BodyEnvelope
	for _, side := range []int{-1, 0, 1} {
		for _, heading := range []float64{-math.Pi / 2, 0, math.Pi / 2} {
			for _, crossSign := range []float64{-1, 1} {
				primary, cross, turn := .3, .25, .25
				velocity := sitenav.Point{X: primary, Y: crossSign * cross}
				if side != 0 {
					velocity = sitenav.Point{X: crossSign * cross, Y: float64(side) * primary}
				}
				speed := math.Hypot(primary, cross)
				center := sitenav.Point{}
				rotation := heading
				for i := 0; i <= 100; i++ {
					elapsed := float64(i) * .01
					afterLease := math.Max(0, elapsed-.2)
					scale := math.Max(0, 1-afterLease/(2*speed))
					yawRate := crossSign * math.Max(0, turn-afterLease)
					if i > 0 {
						center.X += .01 * scale * (velocity.X*math.Cos(rotation) - velocity.Y*math.Sin(rotation))
						center.Y += .01 * scale * (velocity.X*math.Sin(rotation) + velocity.Y*math.Cos(rotation))
						rotation += .01 * yawRate
					}
					if i != 20 && i != 50 && i != 90 {
						continue
					}
					// Every sampled physical corner during the leased command and
					// vector braking must remain inside the checked envelope.
					for _, x := range []float64{-body.HalfLength, body.HalfLength} {
						for _, y := range []float64{-body.HalfWidth, body.HalfWidth} {
							point := sitenav.Point{X: center.X + x*math.Cos(rotation) - y*math.Sin(rotation), Y: center.Y + x*math.Sin(rotation) + y*math.Cos(rotation)}
							cell := sitenav.Cell{X: int(math.Floor(point.X / sitenav.CellSize)), Y: int(math.Floor(point.Y / sitenav.CellSize))}
							grid := measuredTrackingGrid(t)
							grid.Obstacles[cell] = true
							if g1TrackingClearance(grid, sitenav.Pose{Yaw: heading}, body, primary, cross, turn, side, nil) {
								t.Fatalf("physical braking corner escaped: side%d yaw%v cross%v t%v at%v", side, heading, crossSign, elapsed, point)
							}
						}
					}
				}
			}
		}
	}
}

func TestG1CrossBandCoversOffsets(t *testing.T) {
	body := trackingProfile().BodyEnvelope
	primary, cross := .3, .3
	distance := cross * (.2 + math.Hypot(primary, cross))
	n := math.Ceil(2 * distance / .05)
	gap := 2 * distance / n
	for _, side := range []int{-1, 1} {
		for _, offset := range []float64{-distance, distance, -distance + gap/2} {
			grid := measuredTrackingGrid(t)
			// Sample an extreme or between two sweep centerlines, on the back
			// edge of the complete G1 body after some primary travel.
			x, y := offset-body.HalfLength, float64(side)*.15
			cell := sitenav.Cell{X: int(math.Floor(x / sitenav.CellSize)), Y: int(math.Floor(y / sitenav.CellSize))}
			delete(grid.Floor, cell)
			if g1TrackingClearance(grid, sitenav.Pose{}, body, primary, cross, 0, side, nil) {
				t.Fatalf("unknown floor escaped band coverage: side%d offset%v cell%v", side, offset, cell)
			}
		}
	}
}
