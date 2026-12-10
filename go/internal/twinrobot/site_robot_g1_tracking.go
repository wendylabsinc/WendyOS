package twinrobot

import (
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const g1TrackingPoseAge = 100 * time.Millisecond
const g1TrackingMoveLease = 200 * time.Millisecond

type g1DiscoveryTracking struct {
	capture                         time.Time
	peakPrimary, peakCross, peakYaw float64
	peakReverse                     float64
	acceptedAt, acceptedCapture     time.Time
	pending                         *g1TrackingBounds
}

func (r *SiteRobot) g1Tracking() bool {
	return r.observationProfile != nil && r.observationProfile.G1Tracking
}

func (r *SiteRobot) controlInterval() time.Duration {
	if r.g1Tracking() {
		return 50 * time.Millisecond
	}
	return 100 * time.Millisecond
}

// Track the original odometry leg, never a scan-match candidate. The existing
// 6 cm / 0.1 rad guards run before this correction. No new origin or recovery
// resets those limits. Only the explicit G1 transport can use lateral feedback.
func (r *SiteRobot) g1DiscoveryCommandLocked(now time.Time, p sitenav.Pose, move *discoveryMove, speed float64) (forward, lateral, yaw float64, err error) {
	forward, lateral, yaw, err = r.g1DiscoveryRequest(now, p, move, speed)
	if err != nil {
		return 0, 0, 0, err
	}
	move.tracking.capture = p.Captured
	return r.selectG1TrackingVelocity(now, p, move, [3]float64{forward, lateral, yaw})
}

// Calculate feedback without changing the leg or its accepted velocity history.
func (r *SiteRobot) g1DiscoveryRequest(now time.Time, p sitenav.Pose, move *discoveryMove, speed float64) (forward, lateral, yaw float64, err error) {
	if p.Captured.IsZero() || now.Sub(p.Captured) > g1TrackingPoseAge || now.Sub(p.Captured) < -50*time.Millisecond ||
		p.Received.IsZero() || now.Sub(p.Received) > g1TrackingPoseAge {
		return 0, 0, 0, errors.New("G1 tracking needs odometry captured within 100 ms.")
	}
	crossYaw := move.yaw + math.Pi/2
	if move.sidestep != 0 {
		crossYaw = move.yaw
	}
	dx, dy := p.Position.X-move.origin.X, p.Position.Y-move.origin.Y
	cross := dx*math.Cos(crossYaw) + dy*math.Sin(crossYaw)
	heading := math.Remainder(p.Yaw-move.yaw, 2*math.Pi)
	rate, err := r.g1CrossTrackRate(p, move.tracking.capture, crossYaw)
	if err != nil {
		return 0, 0, 0, err
	}
	// Gains operate in metres and seconds. Positive body Y is left; positive
	// yaw is counterclockwise, so positive errors require negative commands.
	if move.sidestep == 0 {
		forward = speed
		lateral = max(-r.observationProfile.LateralSpeed, min(r.observationProfile.LateralSpeed, -6*cross-rate))
	} else {
		forward = max(-r.walkingSpeed(), min(r.walkingSpeed(), -6*cross-rate))
		lateral = float64(move.sidestep) * math.Min(speed, r.observationProfile.LateralSpeed)
	}
	yaw = max(-r.turningSpeed(), min(r.turningSpeed(), -4*heading))
	return forward, lateral, yaw, nil
}

// A delayed controller tick is not a missing sensor packet. Validate every
// accepted odometry interval since the last control sample, and estimate rate
// over the most recent 50 ms of that same history. No receipt timestamp can
// make an old source pose fresh; ReceivePose still owns continuity and posture.
func (r *SiteRobot) g1CrossTrackRate(p sitenav.Pose, previous time.Time, crossYaw float64) (float64, error) {
	base, dt, err := r.g1VelocityInterval(p, previous)
	if err != nil || dt <= 0 {
		return 0, err
	}
	dx, dy := p.Position.X-base.Position.X, p.Position.Y-base.Position.Y
	return (dx*math.Cos(crossYaw) + dy*math.Sin(crossYaw)) / dt, nil
}

func (r *SiteRobot) g1VelocityInterval(p sitenav.Pose, previous time.Time) (sitenav.Pose, float64, error) {
	history := r.poseHistory
	if len(history) == 0 || !history[len(history)-1].Captured.Equal(p.Captured) {
		return sitenav.Pose{}, 0, errors.New("G1 tracking needs its current accepted odometry history.")
	}
	if !previous.IsZero() && p.Captured.Before(previous) {
		return sitenav.Pose{}, 0, errors.New("G1 tracking odometry went backwards.")
	}
	boundary := p.Captured.Add(-g1TrackingPoseAge)
	if !previous.IsZero() && previous.Before(boundary) {
		boundary = previous
	}
	first := len(history) - 1
	for first > 0 && history[first].Captured.After(boundary) {
		first--
	}
	if !previous.IsZero() && history[first].Captured.After(previous) {
		return sitenav.Pose{}, 0, errors.New("G1 tracking accepted odometry history no longer covers the previous command.")
	}
	for i := first + 1; i < len(history); i++ {
		gap := history[i].Captured.Sub(history[i-1].Captured)
		if gap <= 0 || gap > g1TrackingPoseAge {
			return sitenav.Pose{}, 0, errors.New("G1 tracking accepted odometry has a capture gap over 100 ms.")
		}
	}
	base := len(history) - 1
	for base > first && p.Captured.Sub(history[base].Captured) < 50*time.Millisecond {
		base--
	}
	return history[base], p.Captured.Sub(history[base].Captured).Seconds(), nil
}

// Coupled commands need more room than a fixed-yaw translation. Sweep the
// signed primary direction (forward, left, or right) and BOTH cross directions
// through the explicit G1 lease and standard braking horizon. Points between
// parallel sweeps are covered by half-spacing padding. Rotation padding bounds
// the curved center path and every rotated body corner throughout that time.
// Every sweep uses raw observed floor, with no departure-floor exemption.
func g1TrackingClearance(grid sitenav.Grid, pose sitenav.Pose, body sitenav.BodyEnvelope, primary, cross, yaw float64, side int, cells *sitenav.ClearanceCells) bool {
	if !g1TrackingSweepValid(pose, body, primary, cross, yaw, side) {
		return false
	}
	speed := math.Hypot(primary, cross)
	// Vector braking at >=0.5 m/s² takes 2*speed seconds and speed² metres.
	scale := g1TrackingMoveLease.Seconds() + speed
	distance := speed*scale + .05
	crossDistance := cross * scale
	theta := 0.
	if yaw > 0 {
		theta = yaw*g1TrackingMoveLease.Seconds() + yaw*yaw/2 + .05
	}
	// Retain the full center-path/braking allowance. Only the body's rotation
	// uses its exact rectangular extents instead of a corner-displacement disc.
	rotationDisplacement := distance*math.Min(theta, 2) + g1BodyRotationPadding(body, theta)
	travelYaw := pose.Yaw + float64(side)*math.Pi/2
	primaryX, primaryY := math.Cos(travelYaw), math.Sin(travelYaw)
	crossX, crossY := -primaryY, primaryX
	steps := max(1, int(math.Ceil(2*crossDistance/.05)))
	spacing := 2 * crossDistance / float64(steps)
	margin := discoveryMargin + rotationDisplacement + spacing/2
	for i := 0; i <= steps; i++ {
		offset := -crossDistance + float64(i)*spacing
		start := sitenav.Point{X: pose.Position.X + offset*crossX, Y: pose.Position.Y + offset*crossY}
		end := sitenav.Point{X: start.X + distance*primaryX, Y: start.Y + distance*primaryY}
		clear, _ := grid.CheckTranslationCells(start, end, pose.Yaw, margin, nil, cells)
		if !clear {
			return false
		}
	}
	return true
}

// Keep invalid velocity/profile inputs distinct from a measured blocked area.
// The same validation gates both planning admission and execution geometry.
func g1TrackingSweepValid(pose sitenav.Pose, body sitenav.BodyEnvelope, primary, cross, yaw float64, side int) bool {
	if !body.Valid() || !pose.Position.Valid() || !finiteTracking(pose.Yaw) ||
		!finiteTracking(primary) || !finiteTracking(cross) || !finiteTracking(yaw) ||
		primary < 0 || cross < 0 || yaw < 0 || primary > sitenav.WalkingSpeed || cross > sitenav.WalkingSpeed || yaw > sitenav.TurningSpeed || side < -1 || side > 1 {
		return false
	}
	return true
}

// For |angle| <= theta, the maximum X extent of a rotated rectangle is
// a*cos(angle)+b*sin(angle), attained at min(theta, atan2(b,a)) in the first
// quadrant. Beyond that angle the maximum stays hypot(a,b), even across turns
// larger than pi/2. Swapping a and b gives the Y extent. One scalar padding
// must cover both axis increases because CheckTranslationCells expands both.
func g1BodyRotationPadding(body sitenav.BodyEnvelope, theta float64) float64 {
	if theta == 0 {
		return 0
	}
	a, b := body.HalfLength+sitenav.Clearance, body.HalfWidth+sitenav.Clearance
	radius := math.Hypot(a, b)
	extent := func(x, y float64) float64 {
		if theta >= math.Atan2(y, x) {
			return radius
		}
		s, c := math.Sincos(theta)
		return x*c + y*s
	}
	padding := max(0, extent(a, b)-a, extent(b, a)-b)
	// Round outward, without exceeding the previous conservative arc bound.
	return math.Min(padding+1e-12, radius*math.Min(theta, 2))
}

func finiteTracking(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
