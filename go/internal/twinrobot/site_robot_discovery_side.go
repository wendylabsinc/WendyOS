package twinrobot

import (
	"errors"
	"fmt"
	"math"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Use the body-lateral rate from the Go2 manual controls.
const discoveryLateralSpeed = .3

type sidestepMode int

const (
	anySidestep sidestepMode = iota
	awayFromBlockedSide
	recoverySidestep
)

func (p discoveryPlanner) sideView(pose sitenav.Pose, trace *ViewpointDecision, mode sidestepMode) (*discoveryMove, error) {
	var reasons [2]string
	s, c := math.Sincos(pose.Yaw)
	for _, distance := range []float64{discoveryDistance, .3} {
		for index, side := range []int{1, -1} {
			if mode == recoverySidestep && p.history.abortedSide == side && !sitenav.DistinctViewpoint(pose, p.history.abortedSidePose) {
				reasons[index] = "the previous sidestep stopped on this side"
				continue
			}
			offset := float64(side) * distance
			target := sitenav.Point{X: pose.Position.X - s*offset, Y: pose.Position.Y + c*offset}
			if reason := p.viewpointRejection(pose.Position, target); reason != "" {
				reasons[index] = reason
				continue
			}
			var cells sitenav.ClearanceCells
			err := sidestepClearance(p.grid, pose, target, side, &cells)
			direction := "left"
			if side < 0 {
				direction = "right"
			}
			if err != nil {
				reasons[index] = err.Error()
				trace.candidate(0, distance, "sidestep "+direction+": "+err.Error(), cells)
				continue
			}
			if mode == awayFromBlockedSide {
				opposite := sitenav.Point{X: pose.Position.X + s*offset, Y: pose.Position.Y - c*offset}
				if err := sidestepClearance(p.grid, pose, opposite, -side, nil); err == nil {
					continue
				}
			}
			trace.candidate(0, distance, "selected sidestep "+direction, cells)
			move := newDiscoveryLeg(pose, target, 0, p.turnSpeed)
			move.sidestep = side
			return move, nil
		}
	}
	if mode == awayFromBlockedSide {
		return nil, nil // No preference between the two sides.
	}
	return nil, fmt.Errorf("Cannot sidestep left (%s) or right (%s)", reasons[0], reasons[1])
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
