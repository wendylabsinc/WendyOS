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

// Choose the body axis that needs the least rotation to travel along a map leg.
func nearestMapGait(yaw float64, start, goal sitenav.Point) routeGait {
	angle := math.Remainder(sitenav.Heading(start, goal)-yaw, 2*math.Pi)
	gait := routeGait(math.Round(angle / (math.Pi / 2)))
	if gait == -routeBackward {
		return routeBackward
	}
	return gait
}

func (g routeGait) transition(grid sitenav.Grid, start sitenav.Point, yaw float64, goal sitenav.Point) bool {
	if g == routeForward {
		return grid.Transition(start, yaw, goal)
	}
	return g.clearMapLeg(grid, start, yaw, goal)
}

func (g routeGait) clearMapLeg(grid sitenav.Grid, start sitenav.Point, yaw float64, goal sitenav.Point) bool {
	if grid.HasRamp() {
		return false
	}
	heading := sitenav.Heading(start, goal)
	bodyYaw := heading - g.offset()
	forward, lateral := g.axes(sitenav.WalkingSpeed)
	braking := discoveryStoppingDistance(math.Hypot(forward, lateral))
	end := sitenav.Point{X: goal.X + braking*math.Cos(heading), Y: goal.Y + braking*math.Sin(heading)}
	if _, turn := sitenav.Velocity(start, yaw+g.offset(), goal); turn != 0 &&
		!grid.Turn(start, yaw, yaw+math.Copysign(sitenav.TurnStoppingAngle, turn)) {
		return false
	}
	return grid.Turn(start, yaw, bodyYaw) && grid.SweepWithMargin(start, end, bodyYaw, discoveryMargin)
}

// Try the direct gait first. Around a wall, try crossing to either side,
// walking parallel to a body axis, then crossing back to the exact goal.
// Each leg reserves braking room at its own speed. More complex layouts
// fall through to the heading-aware grid search.
func planMapGaits(grid sitenav.Grid, pose sitenav.Pose, goal sitenav.Point) ([]sitenav.Point, []routeGait) {
	start := pose.Position
	if grid.HasRamp() || !start.Valid() || !goal.Valid() || start.Distance(goal) > sitenav.MaxDistance {
		return nil, nil
	}
	direct := []sitenav.Point{start, goal}
	if gaits := checkedMapGaits(grid, pose, direct); gaits != nil {
		return direct, gaits
	}
	if !grid.ClearPose(start, pose.Yaw) || grid.CheckLocalDestination(goal, false) != nil {
		return nil, nil
	}

	// Search progressively wider offsets on both body axes. A zero offset
	// also tests each of the two orders for a simple right-angle route.
	for step := 0; float64(step)*sitenav.CellSize <= sitenav.MaxRouteLength/2; step++ {
		offset := float64(step) * sitenav.CellSize
		for _, yaw := range []float64{pose.Yaw, pose.Yaw + math.Pi/2} {
			s, c := math.Sincos(yaw)
			dx, dy := goal.X-start.X, goal.Y-start.Y
			along, across := dx*c+dy*s, -dx*s+dy*c
			if math.Abs(along) < sitenav.CellSize || math.Abs(along)+math.Abs(across)+2*offset > sitenav.MaxRouteLength {
				continue
			}
			for _, side := range []float64{min(0, across) - offset, max(0, across) + offset} {
				first := sitenav.Point{X: start.X - s*side, Y: start.Y + c*side}
				second := sitenav.Point{X: goal.X - s*(side-across), Y: goal.Y + c*(side-across)}
				path := []sitenav.Point{start}
				if start.Distance(first) > 1e-8 {
					path = append(path, first)
				}
				if second.Distance(goal) > 1e-8 {
					path = append(path, second)
				}
				path = append(path, goal)
				if len(path) < 3 {
					continue
				}
				if gaits := checkedMapGaits(grid, pose, path); gaits != nil {
					return path, gaits
				}
			}
		}
	}
	return nil, nil
}

func checkedMapGaits(grid sitenav.Grid, pose sitenav.Pose, path []sitenav.Point) []routeGait {
	yaw := pose.Yaw
	gaits := make([]routeGait, 0, len(path)-1)
	for i, target := range path[1:] {
		start := path[i]
		gait := nearestMapGait(yaw, start, target)
		if pose.Position.Distance(target) > sitenav.MaxDistance || !gait.clearMapLeg(grid, start, yaw, target) {
			return nil
		}
		gaits = append(gaits, gait)
		yaw = sitenav.Heading(start, target) - gait.offset()
	}
	return gaits
}

func planRoute(grid sitenav.Grid, pose sitenav.Pose, goal sitenav.Point, mapGaits, detour bool) ([]sitenav.Point, []routeGait, error) {
	if mapGaits {
		if path, gaits := planMapGaits(grid, pose, goal); path != nil {
			return path, gaits, nil
		}
	}
	var path []sitenav.Point
	var err error
	if detour {
		path, err = grid.PlanDetour(pose.Position, pose.Yaw, goal)
	} else {
		path, err = grid.PlanPose(pose.Position, pose.Yaw, goal)
	}
	return path, nil, err // Grid search faces forward on every leg.
}

func routeArrivalYaw(path []sitenav.Point, gaits []routeGait, yaw float64) float64 {
	if len(path) < 2 || path[len(path)-2].Distance(path[len(path)-1]) < 1e-9 {
		return yaw
	}
	yaw = sitenav.Heading(path[len(path)-2], path[len(path)-1])
	if len(gaits) > 0 {
		yaw -= gaits[len(gaits)-1].offset()
	}
	return yaw
}

// Grid-search routes use forward gait throughout.
func (r *SiteRobot) currentRouteGait() routeGait {
	if len(r.routeGaits) == 0 {
		return routeForward
	}
	return r.routeGaits[0]
}
