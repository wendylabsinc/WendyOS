package twinrobot

import (
	"errors"
	"math"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Use the body-lateral rate from the Go2 manual controls.
const discoveryLateralSpeed = .3

func (p discoveryPlanner) sideView(pose sitenav.Pose, trace *ViewpointDecision, awayFromObstacle bool) *discoveryMove {
	s, c := math.Sincos(pose.Yaw)
	for _, distance := range []float64{discoveryDistance, .3} {
		for _, side := range []int{1, -1} {
			offset := float64(side) * distance
			target := sitenav.Point{X: pose.Position.X - s*offset, Y: pose.Position.Y + c*offset}
			if p.viewpointRejection(pose.Position, target) != "" {
				continue
			}
			var cells sitenav.ClearanceCells
			err := sidestepClearance(p.grid, pose, target, side, &cells)
			direction := "left"
			if side < 0 {
				direction = "right"
			}
			if err != nil {
				trace.candidate(0, distance, "sidestep "+direction+": "+err.Error(), cells)
				continue
			}
			if awayFromObstacle {
				opposite := sitenav.Point{X: pose.Position.X + s*offset, Y: pose.Position.Y - c*offset}
				var other sitenav.ClearanceCells
				if err := sidestepClearance(p.grid, pose, opposite, -side, &other); err == nil || other.Occupied == nil {
					continue
				}
			}
			trace.candidate(0, distance, "selected sidestep "+direction, cells)
			move := newDiscoveryLeg(pose, target, 0, p.turnSpeed)
			move.sidestep = side
			return move
		}
	}
	return nil
}

// Sweep the chassis at its measured heading through the target and braking
// distance. The forward-only allowance for missing floor aft does not apply.
func sidestepClearance(grid sitenav.Grid, pose sitenav.Pose, target sitenav.Point, side int, cells *sitenav.ClearanceCells) error {
	if cells == nil {
		cells = &sitenav.ClearanceCells{}
	}
	s, c := math.Sincos(pose.Yaw)
	travel := float64(side) * (pose.Position.Distance(target) + discoveryStoppingDistance(discoveryLateralSpeed))
	end := sitenav.Point{X: pose.Position.X - s*travel, Y: pose.Position.Y + c*travel}
	clear, gap := grid.CheckTranslationCells(pose.Position, end, pose.Yaw, discoveryMargin, nil, cells)
	if clear {
		return nil
	}
	if cells.Occupied != nil {
		return errors.New("An obstacle or drop overlaps the sidestep or its stopping area." + cells.HeightMessage())
	}
	if gap != nil {
		return errors.New("LiDAR has not observed all the floor in the sidestep and its stopping area.")
	}
	return errors.New("Invalid sidestep pose.")
}
