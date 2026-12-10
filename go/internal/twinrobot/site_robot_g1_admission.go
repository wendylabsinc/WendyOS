package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// A planned fixed-heading path may lack room for the coupled G1 command and
// measured stopping envelope. Reject that plan before installing or counting
// the leg. A turn must still be checked after it finishes; nothing here permits
// retrying an active leg after its first command or a failed execution check.
func (r *SiteRobot) preflightG1DiscoveryLocked(move *discoveryMove) error {
	speed := discoveryMoveSpeed(move)
	if !r.g1Tracking() || move.turning || move.escape != nil || move.backtrack || speed <= 0 {
		return nil
	}
	speed = math.Min(speed, r.walkingSpeed())
	// Planning held the robot mutex. Its entry timestamp cannot establish
	// that the last accepted odometry or operator lease is still fresh.
	now := time.Now()
	if r.closed || r.ctx.Err() != nil || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	if err := r.discoveryReadinessLocked(now); err != nil {
		return err
	}
	pose := r.observed.Pose
	trial := *move
	forward, lateral, yaw, err := r.g1DiscoveryRequest(now, pose, &trial, speed)
	if err != nil {
		return err
	}
	// Execution advances capture only after feedback validates the previous
	// accepted interval. Mirror that order on the disposable local leg.
	trial.tracking.capture = pose.Captured
	_, err = r.evaluateG1TrackingVelocity(pose, &trial, [3]float64{forward, lateral, yaw})
	// Cancellation/expiry wins even if evaluating the footprint took time.
	if r.closed || r.ctx.Err() != nil || time.Since(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	var blocked g1ClearanceError
	if errors.As(err, &blocked) {
		return fmt.Errorf("%w: %v", ErrDiscoveryBlocked, err)
	}
	return err
}
