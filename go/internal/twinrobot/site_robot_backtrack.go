package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const backtrackSpeed = -.6 // Signed longitudinal rate used by the Go2 remote control.

// Keep distance-spaced odometry independently of the search owner. A camera
// wait or the handoff from localization to object search can outlast poseHistory.
type approachTrail struct {
	points []sitenav.Pose
	end    sitenav.Pose
}

func (t *approachTrail) record(p sitenav.Pose) {
	if len(t.points) == 0 || p.Position.Distance(t.points[len(t.points)-1].Position) >= .025 {
		if len(t.points) == 64 {
			copy(t.points, t.points[1:])
			t.points = t.points[:63]
		}
		t.points = append(t.points, p)
	}
	t.end = p
}

func (r *SiteRobot) observeApproachLocked(previousCapture time.Time) {
	p := r.observed.Pose
	if p.Captured.Sub(previousCapture) > sitenav.MaxAge {
		r.approachTrail = approachTrail{}
	}
	if r.discoveryMove != nil && r.discoveryMove.sentForward {
		r.approachTrail.record(p)
	} else if p.Position.Distance(r.approachTrail.end.Position) > .06 {
		r.approachTrail = approachTrail{}
	}
}

// Keep just the suffix that can be retraced without rotating or cutting a
// corner. Project onto the current body axis since reverse MOVE has no steering.
func (t *approachTrail) straightDistance(p sitenav.Pose) float64 {
	if len(t.points) == 0 || p.Position.Distance(t.end.Position) > .06 {
		return 0
	}
	s, c := math.Sincos(p.Yaw)
	var distance float64
	for i := len(t.points) - 1; i >= 0; i-- {
		q := t.points[i]
		dx, dy := p.Position.X-q.Position.X, p.Position.Y-q.Position.Y
		along := dx*c + dy*s
		if p.Captured.Sub(q.Captured) > 5*time.Minute || math.Abs(math.Remainder(q.Yaw-p.Yaw, 2*math.Pi)) > .1 ||
			math.Abs(-dx*s+dy*c) > .04 || along < distance-.025 {
			break
		}
		distance = math.Max(distance, along)
	}
	return math.Min(.6, distance)
}

type approachSegment struct {
	pocket        sitenav.Point
	yaw, distance float64
}

// Reject forward legs which follow the pocket we just backed out of. A turn
// across the aisle or a move elsewhere with the same heading is still eligible.
func (a *approachSegment) enters(start, target sitenav.Point) bool {
	if a == nil {
		return false
	}
	dx, dy := target.X-start.X, target.Y-start.Y
	if math.Abs(math.Remainder(math.Atan2(dy, dx)-a.yaw, 2*math.Pi)) > math.Pi/5 {
		return false
	}
	s, c := math.Sincos(a.yaw)
	steps := int(math.Ceil(math.Hypot(dx, dy) / .05))
	for i := 1; i <= steps; i++ {
		f := float64(i) / float64(steps)
		x, y := start.X+f*dx-a.pocket.X, start.Y+f*dy-a.pocket.Y
		along := x*c + y*s
		if along >= -a.distance && along <= .25 && math.Abs(-x*s+y*c) <= .15 {
			return true
		}
	}
	return false
}

func backtrackTurnRoom(grid sitenav.Grid, pos sitenav.Point, yaw, speed float64) bool {
	side, _, _ := planSearchLook(grid, sitenav.Pose{Position: pos, Yaw: yaw}, 0, speed)
	return side != 0
}

func (m *discoveryMove) operation() string {
	if m.sidestep != 0 {
		return "Discovery sidestep"
	}
	if m.backtrack {
		return "Backtrack"
	}
	if m.relativeSpeed < 0 {
		return "Backward movement"
	}
	if m.relativeSpeed > 0 {
		return "Forward movement"
	}
	return "Discovery"
}

// Require a stationary interval after the most recent acknowledged STOP.
// A delayed scan or a still-coasting robot cannot authorize the reversal.
func (r *SiteRobot) settledForBacktrack() bool {
	p := r.observed.Pose
	if r.lastStopAt.IsZero() || !r.observed.CloudAt.After(r.lastStopAt) {
		return false
	}
	for i := len(r.poseHistory) - 1; i >= 0; i-- {
		q := r.poseHistory[i]
		if !q.Captured.After(r.lastStopAt) || !q.Received.After(r.lastStopAt) ||
			q.Position.Distance(p.Position) > .01 || math.Abs(math.Remainder(q.Yaw-p.Yaw, 2*math.Pi)) > .015 {
			return false
		}
		if p.Captured.Sub(q.Captured) >= 100*time.Millisecond {
			return p.Captured.Sub(q.Captured) <= sitenav.MaxAge
		}
	}
	return false
}

// Fresh scans can reveal a safe step or turn even when there is no trail to retrace.
var ErrNoBacktrackTrail = errors.New("no recent straight approach to retrace")

func (o *LocalizationSearchOwner) ObjectSearchBacktrack(logical uint64) error {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := o.nextLocked(logical, true); err != nil {
		return err
	}
	h := &r.discoveryHistory
	if h.root != o.generation || h.epoch != r.poseEpoch || len(h.visited) == 0 || h.blockedApproach != nil {
		return errors.New("Backtrack is unavailable for this search.")
	}
	now := time.Now()
	if now.Sub(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	// A search can hit its first blocked viewpoint without having moved.
	// Waiting for post-Stop samples in that case can never establish a trail.
	if r.lastStopAt.IsZero() {
		return fmt.Errorf("%w: no acknowledged Stop from a previous approach", ErrNoBacktrackTrail)
	}
	if err := r.discoveryReadinessLocked(now); err != nil {
		return err
	}
	p := r.observed.Pose
	distance := r.approachTrail.straightDistance(p)
	if distance < .10 {
		return fmt.Errorf("%w: at least 10 cm are required", ErrNoBacktrackTrail)
	}
	if !r.settledForBacktrack() {
		return fmt.Errorf("%w: Backtrack requires fresh stationary odometry and LiDAR after Stop.", ErrObservationUnavailable)
	}
	departure := r.departureLocked(now)
	if departure != nil {
		departure.SearchStart = o.startFloor
	}
	grid := r.observed.DepartureGrid(departure)
	s, c := math.Sincos(p.Yaw)
	var target sitenav.Point
	// Stop at the first sampled point with room to turn, or at the measured
	// end of the bounded retreat and check again with the next scan.
	for d := .05; ; d += .05 {
		leg := math.Min(d, distance)
		target = sitenav.Point{X: p.Position.X - c*leg, Y: p.Position.Y - s*leg}
		if target.Distance(h.visited[0]) > 1.3 {
			return errors.New("Backtrack would exceed the discovery radius.")
		}
		if leg == distance || backtrackTurnRoom(grid, target, p.Yaw, r.effectiveLookSpeed(searchTurnSpeed)) {
			break
		}
	}
	if err := discoveryClearanceErrorAtSpeed(grid, p.Position, target, p.Yaw, backtrackSpeed, p.Yaw); err != nil {
		return fmt.Errorf("Backtrack blocked behind Go2: %w", err)
	}
	h.blockedApproach = &approachSegment{pocket: p.Position, yaw: p.Yaw, distance: distance}
	r.approachTrail = approachTrail{}
	r.clearMotionFailureLocked()
	r.heartbeat, r.started = now, now
	r.discoveryMove = &discoveryMove{origin: p.Position, target: target, yaw: p.Yaw, progressAt: now, epoch: r.poseEpoch, backtrack: true}
	r.departure, r.discoveryState, r.moving = departure, 1, true
	r.route, r.preview, r.localizations = nil, nil, nil
	r.message = "Backing along the measured approach."
	return nil
}
