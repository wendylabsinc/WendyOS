package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func validWalkDistance(distance float64) bool {
	return !math.IsNaN(distance) && !math.IsInf(distance, 0) && distance >= .1 && distance <= 2
}

// Only an unobserved floor cell at admission can start a drive-panel localization.
type walkFloorGap struct{ error }

// walkStraightLocked starts a finite straight movement in live odometry. It shares
// discovery's measured progress, drift, stopping horizon and command watchdog;
// it neither needs a room alignment nor permits unobserved floor along the path.
func (r *SiteRobot) walkStraightLocked(direction string, distance float64) error {
	if !validWalkDistance(distance) {
		return errors.New("Walking distance must be 0.1 to 2 meters.")
	}
	now := time.Now()
	if r.closed || r.ctx.Err() != nil || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return errors.New("The robot controller is no longer active.")
	}
	if r.moving || r.stopUnconfirmed {
		return errors.New("Stop Go2 before starting a walk.")
	}
	if err := r.observed.Ready(now); err != nil {
		return fmt.Errorf("%w: %v", ErrObservationUnavailable, err)
	}
	p := r.observed.Pose
	departure := r.departureLocked(now)
	grid := r.observed.Grid.WithDeparture(departure)
	s, c := math.Sincos(p.Yaw)
	move := &discoveryMove{origin: p.Position, yaw: p.Yaw, progressAt: now, epoch: r.poseEpoch}
	switch direction {
	case "left", "right":
		move.sidestep = 1
		if direction == "right" {
			move.sidestep = -1
		}
		offset := float64(move.sidestep) * distance
		move.target = sitenav.Point{X: p.Position.X - s*offset, Y: p.Position.Y + c*offset}
		move.relativeSpeed = discoveryLateralSpeed
		if err := sidestepClearance(grid, p, move.target, move.sidestep, nil); err != nil {
			return err
		}
	case "forward", "backward":
		offset := distance
		move.relativeSpeed = sitenav.WalkingSpeed
		if direction == "backward" {
			offset, move.relativeSpeed = -distance, backtrackSpeed
		}
		move.target = sitenav.Point{X: p.Position.X + c*offset, Y: p.Position.Y + s*offset}
		if err := discoveryClearanceErrorAtSpeed(grid, p.Position, move.target, p.Yaw, move.relativeSpeed, p.Yaw); err != nil {
			return err
		}
	default:
		return errors.New("Unknown walking direction.")
	}
	r.clearMotionFailureLocked()
	r.discoveryMove = move
	r.discoveryState = 1
	r.departure = departure
	r.route, r.preview, r.localizations = nil, nil, nil
	r.started, r.moving = now, true
	r.message = fmt.Sprintf("Moving %s %.2f meters", direction, distance)
	return nil
}
