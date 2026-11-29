package twinrobot

import (
	"math"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Each gait travels along one body axis. Its offset is measured from the nose.
type routeGait int

const (
	routeRight    routeGait = -1
	routeForward  routeGait = 0
	routeLeft     routeGait = 1
	routeBackward routeGait = 2
)

func (g routeGait) offset() float64 { return float64(g) * math.Pi / 2 }

func (g routeGait) axes(speed float64) (forward, lateral float64) {
	if speed == 0 {
		return 0, 0
	}
	switch g {
	case routeLeft, routeRight:
		return 0, float64(g) * discoveryLateralSpeed
	case routeBackward:
		return backtrackSpeed, 0
	default:
		return speed, 0
	}
}

// Use the nearest body axis for a direct map leg. Fall back to normal route
// planning when the body cannot turn into that stance or sweep the segment.
func directMapGait(grid sitenav.Grid, pose sitenav.Pose, goal sitenav.Point) routeGait {
	if pose.Position.Distance(goal) > sitenav.MaxDistance {
		return routeForward
	}
	angle := math.Remainder(sitenav.Heading(pose.Position, goal)-pose.Yaw, 2*math.Pi)
	gait := routeGait(math.Round(angle / (math.Pi / 2)))
	if gait == -routeBackward {
		gait = routeBackward
	}
	if gait != routeForward && gait.transition(grid, pose.Position, pose.Yaw, goal) {
		return gait
	}
	return routeForward
}

func (g routeGait) transition(grid sitenav.Grid, start sitenav.Point, yaw float64, goal sitenav.Point) bool {
	if g == routeForward {
		return grid.Transition(start, yaw, goal)
	}
	if grid.HasRamp() {
		return false
	}
	heading := sitenav.Heading(start, goal)
	bodyYaw := heading - g.offset()
	forward, lateral := g.axes(sitenav.WalkingSpeed)
	braking := discoveryStoppingDistance(math.Hypot(forward, lateral))
	end := sitenav.Point{X: goal.X + braking*math.Cos(heading), Y: goal.Y + braking*math.Sin(heading)}
	return grid.Turn(start, yaw, bodyYaw) && grid.SweepWithMargin(start, end, bodyYaw, discoveryMargin)
}
