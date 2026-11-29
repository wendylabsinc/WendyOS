package twinrobot

import (
	"math"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Keep the measured heading when a nearby wall blocks turns and ordinary
// padded routes. Prefer backing away before walking alongside the wall.
func (p discoveryPlanner) escapeView(pose sitenav.Pose, trace *ViewpointDecision, sideOnly bool) *discoveryMove {
	departure := p.grid.TranslationDeparture(pose, discoveryMargin)
	directions := []int{0, 1, -1}
	if sideOnly {
		directions = directions[1:]
	}
	for _, side := range directions {
		if side != 0 && side == p.history.abortedSide && !sitenav.DistinctViewpoint(pose, p.history.abortedSidePose) {
			continue
		}
		axis, name := escapeDirection(pose.Yaw, side)
		for _, distance := range []float64{discoveryDistance, .3} {
			target := sitenav.Point{X: pose.Position.X + axis.X*distance, Y: pose.Position.Y + axis.Y*distance}
			if p.viewpointRejection(pose.Position, target) != "" {
				continue
			}
			move := newDiscoveryLeg(pose, target, 0, p.turnSpeed)
			move.escape, move.sidestep = departure, side
			var cells sitenav.ClearanceCells
			if !move.escapeClear(p.grid, pose, &cells) {
				trace.candidate(0, distance, name+" blocked", cells)
				continue
			}
			trace.candidate(0, distance, "selected "+name, cells)
			return move
		}
	}
	return nil
}

func escapeDirection(yaw float64, side int) (sitenav.Point, string) {
	s, c := math.Sincos(yaw)
	switch side {
	case 1:
		return sitenav.Point{X: -s, Y: c}, "left sidestep"
	case -1:
		return sitenav.Point{X: s, Y: -c}, "right sidestep"
	default:
		return sitenav.Point{X: -c, Y: -s}, "reverse viewpoint"
	}
}

func (m *discoveryMove) escapeClear(grid sitenav.Grid, pose sitenav.Pose, cells *sitenav.ClearanceCells) bool {
	axis, _ := escapeDirection(pose.Yaw, m.sidestep)
	travel := pose.Position.Distance(m.target) + discoveryStoppingDistance(discoveryMoveSpeed(m))
	end := sitenav.Point{X: pose.Position.X + axis.X*travel, Y: pose.Position.Y + axis.Y*travel}
	clear, _ := grid.CheckEscapeTranslation(pose.Position, end, pose.Yaw, discoveryMargin, cells, m.escape)
	return clear
}
