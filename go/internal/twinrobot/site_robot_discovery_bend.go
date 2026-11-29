package twinrobot

import (
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func discoveryStoppingDistance(speed float64) float64 {
	return math.Abs(speed)*.5 + speed*speed + .05
}

// The watchdog checks braking room from each measured pose. During planning,
// sweep that same area through the end of the leg to avoid predictable stops.
func discoveryArrivalClear(grid sitenav.Grid, start, target sitenav.Point, yaw float64, evidence *sitenav.ClearanceCells) bool {
	d := discoveryStoppingDistance(discoverySpeed)
	end := sitenav.Point{X: target.X + d*math.Cos(yaw), Y: target.Y + d*math.Sin(yaw)}
	clear, _ := grid.CheckTranslationCells(start, end, yaw, discoveryMargin, forwardFloorRequired(sitenav.Departure{Position: start, Yaw: yaw}), evidence)
	return clear
}

// Sample either side of a clear heading at the same walking distance. Choose
// the middle of the contiguous opening so a small settling error is less
// likely to put the braking footprint back against the obstacle.
func (p discoveryPlanner) centerClearHeading(pose sitenav.Pose, nominal *discoveryMove) *discoveryMove {
	const step = 2.5 * math.Pi / 180
	angle := math.Remainder(nominal.yaw-pose.Yaw, 2*math.Pi)
	distance := nominal.origin.Distance(nominal.target)
	var choices [7]*discoveryMove
	const center = len(choices) / 2
	choices[center] = nominal
	lo, hi := 0, 0
	for _, side := range []int{-1, 1} {
		for i := 1; i <= center; i++ {
			offset := side * i
			heading := angle + float64(offset)*step
			if math.Abs(heading) > math.Pi/2 {
				break
			}
			move, _ := p.straightView(pose, []float64{heading}, []float64{distance}, nil)
			if move == nil || !move.checkArrival {
				break
			}
			choices[center+offset] = move
			lo, hi = min(lo, offset), max(hi, offset)
		}
	}
	// Round an even-width opening toward the nominal heading.
	return choices[center+(lo+hi)/2]
}

// A drift stop can leave a short, clear turn or a straight walk to a new
// viewpoint. Recheck both from the stationary pose within the same order.
// The replacement cannot replan again or renew the original 12-second limit.
func (r *SiteRobot) replanSettledTurnLocked(now time.Time, remaining float64) bool {
	move, pose := r.discoveryMove, r.observed.Pose
	history := r.discoveryHistory
	if len(history.visited) == 0 || pose.Position.Distance(history.visited[0]) > 1.3 {
		return false
	}
	angles := []float64{0}
	if remaining*move.turnDirection > 0 {
		angles = append(angles, remaining)
	}
	planner := discoveryPlanner{grid: r.searchGridLocked(r.departure, move.search), history: history, turnSpeed: move.turnSpeed}
	next, _ := planner.straightView(pose, angles, []float64{move.origin.Distance(move.target)}, nil)
	if next == nil || !next.checkArrival {
		return false
	}
	next.progressAt, next.epoch = now, move.epoch
	if next.turning {
		next.measurement = move.measurement
	} else if m := move.measurement; m != nil {
		m.observe(r)
		m.StopReason = "Stopped after turn drift. A straight walk is clear from the settled heading."
	}
	next.search = move.search
	r.discoveryMove = next
	return true
}

// Search a short first leg followed by a turn to a separated viewpoint.
// The two legs together fit the existing 0.6 m viewpoint distance limit.
func (p discoveryPlanner) viaBend(pose sitenav.Pose, angles []float64) *discoveryMove {
	if pose.Position.Distance(p.history.visited[0]) > 1.3 {
		return nil
	}
	// Planning runs under the controller lock. Yield well within the
	// 600 ms operator lease if the scan has many nearly feasible bends.
	deadline := time.Now().Add(50 * time.Millisecond)
	for _, angle := range angles {
		if time.Now().After(deadline) {
			return nil
		}
		yaw := pose.Yaw + angle
		if angle != 0 && !p.grid.TurnWithMargin(pose.Position, pose.Yaw, yaw+math.Copysign(turnClearanceAngle(p.turnSpeed), angle), discoveryMargin) {
			continue
		}
		for _, distance := range []float64{.2, .1} {
			bend := sitenav.Point{X: pose.Position.X + distance*math.Cos(yaw), Y: pose.Position.Y + distance*math.Sin(yaw)}
			if bend.Distance(p.history.visited[0]) > 1.3 || p.history.blockedApproach.enters(pose.Position, bend) ||
				!discoveryArrivalClear(p.grid, pose.Position, bend, yaw, nil) {
				continue
			}
			atBend := sitenav.Pose{Position: bend, Yaw: yaw}
			next, _ := p.straightView(atBend, angles[1:], []float64{discoveryDistance, .3}, nil)
			if next != nil && next.checkArrival {
				first := newDiscoveryLeg(pose, bend, angle, p.turnSpeed)
				first.checkArrival = true
				first.nextView = &next.target
				return first
			}
		}
	}
	return nil
}

// Keep the original departure allowance, owner and movement deadline. A bend
// is an intermediate stop, so it never counts as a reached localization view.
func (r *SiteRobot) stepDiscoveryBendLocked(now time.Time, arrived bool) {
	move, pose := r.discoveryMove, r.observed.Pose
	if offset := pose.Position.Distance(move.target); arrived && offset > .1 {
		r.message = fmt.Sprintf("Discovery stopped %.3f m from the waypoint after braking (maximum 0.100 m).", offset)
		r.stopLocked()
		return
	}
	if now.Sub(move.turnStopAt) > 2*time.Second {
		r.message = "Discovery stopped after waiting two seconds for stationary odometry and fresh LiDAR at the waypoint."
		r.stopLocked()
		return
	}
	if !move.settledAfterStop(pose) || !r.observed.CloudAt.After(move.turnStopAt) {
		return
	}
	if !arrived {
		// The body stopped short. The next tick may issue one more checked
		// forward command from this pose. Keep the original stall deadline,
		// leg origin, departure floor and viewpoint budget.
		move.waitingAtBend, move.sentForward = false, false
		return
	}
	target := *move.nextView
	yaw := sitenav.Heading(pose.Position, target)
	angle := math.Remainder(yaw-pose.Yaw, 2*math.Pi)
	grid := r.searchGridLocked(r.departure, move.search)
	if math.Abs(angle) > math.Pi/2 || pose.Position.Distance(r.discoveryHistory.visited[0]) > 1.3 ||
		r.discoveryHistory.blockedApproach.enters(pose.Position, target) ||
		!grid.TurnWithMargin(pose.Position, pose.Yaw, yaw+math.Copysign(turnClearanceAngle(move.turnSpeed), angle), discoveryMargin) ||
		!discoveryArrivalClear(grid, pose.Position, target, yaw, nil) {
		r.message = "Discovery stopped at the waypoint. The next leg no longer has a clear route."
		r.stopForReplanLocked()
		return
	}
	next := newDiscoveryLeg(pose, target, angle, move.turnSpeed)
	next.checkArrival, next.progressAt, next.epoch = true, now, move.epoch
	if next.turning && move.search != nil {
		next.measurement = move.search.beginTurn("viewpoint", pose, next.yaw, next.turnDirection*next.turnSpeed)
	}
	next.search = move.search
	r.discoveryMove = next
}
