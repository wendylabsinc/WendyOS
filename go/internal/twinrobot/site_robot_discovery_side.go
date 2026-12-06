package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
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
	travel := float64(side) * (pose.Position.Distance(target) + grid.StoppingDistance(0, discoveryLateralSpeed))
	end := sitenav.Point{X: pose.Position.X - s*travel, Y: pose.Position.Y + c*travel}
	clear, gap := grid.CheckTranslationCells(pose.Position, end, pose.Yaw, discoveryMargin, nil, cells)
	if clear {
		return nil
	}
	if cells.Occupied != nil {
		return errors.New("An obstacle or drop overlaps the sidestep or its stopping area." + cells.HeightMessage())
	}
	if gap != nil {
		return walkFloorGap{errors.New("LiDAR has not observed all the floor in the sidestep and its stopping area.")}
	}
	return errors.New("Invalid sidestep pose.")
}

// Credit the measured stance after braking within the checked side corridor.
func (r *SiteRobot) settleSidestepLocked(now time.Time, progress, drift, yawError float64) bool {
	move, pose := r.discoveryMove, r.observed.Pose
	cornerRadius := math.Hypot(sitenav.HalfLength+sitenav.Clearance, sitenav.HalfWidth+sitenav.Clearance)
	cornerDrift := 2 * cornerRadius * math.Sin(yawError/2)
	// The heading limit triggers braking. While settling, the rotated body
	// and cross-track drift must still fit in the checked corridor.
	if move.firstLateralAt.IsZero() || !pose.Captured.After(move.firstLateralAt) || progress < .025 || drift+cornerDrift > discoveryMargin {
		return false
	}
	grid := r.searchGridLocked(r.departure, move.search)
	if err := grid.PoseClearanceError(pose.Position, pose.Yaw, "the sidestep viewpoint"); err != nil {
		r.message = "Discovery sidestep stopped: " + err.Error()
		r.stopLocked()
		return true
	}
	if !move.settlingSidestep {
		if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
			r.message = siteCommandFailure("Discovery sidestep stop", err)
			r.stopLocked()
			return true
		}
		move.settlingSidestep = true
		move.turnStopAt = now
		if ack := time.Now(); ack.After(now) {
			move.turnStopAt = ack
		}
		move.turnSampleAt = time.Time{}
		r.message = "Sidestep stopped. Checking the measured viewpoint."
		return true
	}
	if now.Sub(move.turnStopAt) > 2*time.Second {
		r.message = "Sidestep stopped without confirming stationary odometry and fresh LiDAR."
		r.stopLocked()
		return true
	}
	if !move.settledAfterStop(pose) || r.observed.CloudAt.Before(move.turnSampleAt) {
		return true
	}
	if move.relativeSpeed != 0 {
		target := move.origin.Distance(move.target)
		// Allow the expected coast at the commanded speed (v² at 0.5 m/s²).
		if progress < target-.05 || progress > target+move.relativeSpeed*move.relativeSpeed || drift > .06 {
			r.message = fmt.Sprintf("Sidestep stopped outside the requested path (%.2f of %.2f m, %.2f m drift).", progress, target, drift)
			r.stopLocked()
		} else {
			r.finishDiscoveryLocked()
		}
		return true
	}
	planner := discoveryPlanner{history: r.discoveryHistory}
	if planner.viewpointRejection(move.origin, pose.Position) == "" {
		r.finishDiscoveryLocked()
	} else {
		r.message = "Sidestep stopped before reaching a distinct viewpoint. Checking another route."
		move.settlingSidestep = false // Stop and fresh stationary measurements confirmed.
		r.stopForReplanLocked()
	}
	return true
}
