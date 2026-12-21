package twinrobot

import (
	"errors"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// One explicit approval, one sequence, one operator lease and one cumulative
// time/distance budget. Stops are not commands that can be replayed later.
type roomTrip struct {
	plan        *RoomPlan
	arrived     time.Time
	turnStarted time.Time
	turnOrigin  sitenav.Point
	lastYaw     float64
	turnSign    float64
}

func (r *SiteRobot) GuardedRoomRoute(sequence uint64, frame string, plan *RoomPlan, guard func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if guard == nil || plan == nil || !strings.EqualFold(frame, plan.frame) || len(plan.Stops) == 0 || len(plan.Stops) > MaxRoomStops ||
		len(plan.ends) != len(plan.Stops) || plan.epoch != r.poseEpoch || plan.supervised != r.roundedScan() || r.streamDisconnected || r.stopUnconfirmed || r.moving || r.intentActive {
		return errors.New("The Go2 needs a fresh route.")
	}
	if plan.supervised {
		if err := verifyShortPath(plan.Path); err != nil {
			return err
		}
	}
	first := plan.Stops[0]
	if err := r.siteDestinationLocked(sequence, frame, first.Point.X, -first.Point.Y, &first.Floor, true, guard); err != nil {
		return err
	}
	r.roomTrip = &roomTrip{plan: plan}
	return r.checkApprovedLegLocked()
}

// Revalidate every leg on the current grid. Never follow a changed route
// around an obstacle when the operator approved a different path.
func (r *SiteRobot) checkApprovedLegLocked() error {
	plan := r.roomTrip.plan
	i := r.roomStopsReached
	start := 0
	if i > 0 {
		start = plan.ends[i-1]
	}
	end := plan.ends[i]
	if start >= 0 && end > start && end < len(plan.Path) && end-start == len(r.route) && len(r.preview) == end-start+1 {
		matches := true
		for j, point := range r.preview {
			if r.alignment.ToSite(point).Distance(plan.Path[start+j]) > .12 {
				matches = false
				break
			}
		}
		if matches && r.observed.Ready(time.Now()) == nil && time.Since(r.heartbeat) <= 600*time.Millisecond && r.routeGuard != nil && r.routeGuard() == nil && r.checkArrivalLeg(time.Now()) == nil {
			return nil
		}
	}
	r.message = "Route changed. Check the Go2 before trying again."
	r.stopLocked()
	return errors.New(r.message)
}

func roomTurnClear(grid sitenav.Grid, p sitenav.Point, yaw, target float64, supervised bool) bool {
	delta := math.Remainder(target-yaw, 2*math.Pi)
	if math.Abs(delta) < .06 {
		return grid.ClearPose(p, yaw)
	}
	brake := sitenav.TurnStoppingAngle
	if supervised {
		brake += sitenav.TurningSpeed * sitenav.SupervisedArrivalMaxAge.Seconds()
	}
	// Split the sweep so that padding a near-180 degree turn does not cause
	// the clearance check to take the shorter arc in the opposite direction.
	return grid.Turn(p, yaw, target) && grid.Turn(p, target, target+math.Copysign(brake, delta))
}

// stepLocked has checked the guard, odometry, heartbeat, height and sensor
// clock for this tick. After each STOP require new measurements before a
// turn or the next leg. A failure clears the complete approved trip.
func (r *SiteRobot) stepRoomVisitLocked(now time.Time) {
	trip := r.roomTrip
	pose := r.observed.Pose
	if pose.Position.Distance(r.goal) > .10 || trip.plan.epoch != r.poseEpoch || r.routeGuard == nil || !r.strictMeasuredFloor || r.goalHeight == nil || r.streamDisconnected {
		r.message = "Go2 moved away from the stop."
		r.stopLocked()
		return
	}
	stop := trip.plan.Stops[r.roomStopsReached]
	final := r.roomStopsReached+1 == len(trip.plan.Stops)
	target := pose.Yaw
	if stop.Heading != nil {
		target = *stop.Heading - r.alignment.Rotation
	}
	delta := math.Remainder(target-pose.Yaw, 2*math.Pi)
	facing := math.Abs(delta) < .06
	if trip.arrived.IsZero() || facing && !trip.turnStarted.IsZero() {
		r.forwardOrigin = nil
		r.route = nil
		r.routeGaits = nil
		if final && facing {
			r.message = "Arrived"
			if r.stopLocked() == nil {
				r.roomStopsReached++
			}
			return
		}
		if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
			r.message = "Could not confirm the waypoint stop."
			r.stopLocked()
			return
		}
		trip.arrived = time.Now()
		trip.turnStarted = time.Time{}
		r.message = "Checking the next step."
		return
	}
	if !pose.Received.After(trip.arrived) || !r.observed.CloudAt.After(trip.arrived) {
		return
	}
	if !facing {
		sign := math.Copysign(1, delta)
		if trip.turnStarted.IsZero() {
			trip.turnStarted, trip.turnOrigin, trip.lastYaw, trip.turnSign = now, pose.Position, pose.Yaw, sign
		}
		if sign != trip.turnSign || now.Sub(trip.turnStarted) > 6*time.Second || pose.Position.Distance(trip.turnOrigin) > .08 ||
			math.Remainder(pose.Yaw-trip.lastYaw, 2*math.Pi)*sign < -.08 ||
			!roomTurnClear(r.observed.Grid, pose.Position, pose.Yaw, target, r.arrivalLeg != nil) {
			r.message = "Go2 could not finish the turn safely."
			r.stopLocked()
			return
		}
		trip.lastYaw = pose.Yaw
		r.message = "Turning"
		if err := r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, 0, 0, sign*sitenav.TurningSpeed); err != nil {
			r.message = siteCommandFailure("Turn", err)
			r.stopLocked()
		}
		return
	}
	r.roomStopsReached++
	if final {
		r.message = "Arrived"
		r.stopLocked()
		return
	}
	next := trip.plan.Stops[r.roomStopsReached]
	trip.arrived = time.Time{}
	started := r.started
	err := r.planRouteLocked(r.alignment, next.Point, true, true, &next.Floor)
	r.started = started
	if err != nil {
		r.message = err.Error()
		r.stopLocked()
		return
	}
	_ = r.checkApprovedLegLocked()
}
