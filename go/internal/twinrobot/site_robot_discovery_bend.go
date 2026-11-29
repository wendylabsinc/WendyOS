package twinrobot

import (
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

// Search a short first leg followed by a turn to a separated viewpoint.
// The two legs together fit the existing 0.6 m viewpoint distance limit.
func (p discoveryPlanner) viaBend(pose sitenav.Pose, angles []float64) *discoveryMove {
	for _, angle := range angles {
		yaw := pose.Yaw + angle
		if angle != 0 && !p.grid.TurnWithMargin(pose.Position, pose.Yaw, yaw+math.Copysign(turnClearanceAngle(p.turnSpeed), angle), discoveryMargin) {
			continue
		}
		for _, distance := range []float64{.2, .1} {
			bend := sitenav.Point{X: pose.Position.X + distance*math.Cos(yaw), Y: pose.Position.Y + distance*math.Sin(yaw)}
			if pose.Position.Distance(p.history.visited[0]) > 1.3 || bend.Distance(p.history.visited[0]) > 1.3 || p.history.blockedApproach.enters(pose.Position, bend) ||
				!discoveryArrivalClear(p.grid, pose.Position, bend, yaw, nil) {
				continue
			}
			atBend := sitenav.Pose{Position: bend, Yaw: yaw}
			next, _ := p.straightView(atBend, angles[1:], []float64{discoveryDistance, .3}, nil)
			if next != nil && next.checkArrival {
				first := p.leg(pose, bend, angle)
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
func (r *SiteRobot) stepDiscoveryBendLocked(now time.Time) {
	move, pose := r.discoveryMove, r.observed.Pose
	if now.Sub(move.turnStopAt) > 2*time.Second || pose.Position.Distance(move.target) > .1 {
		r.message = "Discovery stopped before Go2 settled at the waypoint."
		r.stopLocked()
		return
	}
	if !move.settledAfterStop(pose) || !r.observed.CloudAt.After(move.turnStopAt) {
		return
	}
	target := *move.nextView
	yaw := sitenav.Heading(pose.Position, target)
	angle := math.Remainder(yaw-pose.Yaw, 2*math.Pi)
	grid := r.observed.Grid.WithDeparture(r.departure)
	if math.Abs(angle) > math.Pi/2 || pose.Position.Distance(r.discoveryHistory.visited[0]) > 1.3 ||
		r.discoveryHistory.blockedApproach.enters(pose.Position, target) ||
		!grid.TurnWithMargin(pose.Position, pose.Yaw, yaw+math.Copysign(turnClearanceAngle(move.turnSpeed), angle), discoveryMargin) ||
		!discoveryArrivalClear(grid, pose.Position, target, yaw, nil) {
		r.message = "Discovery stopped at the waypoint. The next leg no longer has a clear route."
		r.stopForReplanLocked()
		return
	}
	r.discoveryMove = &discoveryMove{origin: pose.Position, target: target, yaw: yaw, startYaw: pose.Yaw,
		turning: true, checkArrival: true, turnDirection: math.Copysign(1, angle), turnSpeed: move.turnSpeed, progressAt: now, epoch: move.epoch}
}
