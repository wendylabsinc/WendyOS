package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// A look turn is explicit, bounded and independent of the unconfirmed site
// transform. Clearance is evaluated in the live odometry frame throughout.
type siteLookTurn struct {
	origin                         sitenav.Point
	startYaw, targetYaw, direction float64
	speed                          float64
	progressYaw                    float64
	progressAt                     time.Time
	startFloor                     *sitenav.StartingTurnFloor
}

// LocalizationTurnCount bounds the number of search turns. A full step is 60 degrees.
const LocalizationTurnCount = 6

const lookAngle = 2 * math.Pi / LocalizationTurnCount

// Use the navigation turning rate. The previous 0.5 rad/s look rate was
// rejected on hardware; stop at the bounded angle instead of tapering.
const lookSpeed = sitenav.TurningSpeed
const searchTurnSpeed = 1.0

// Small looks still shift the camera view in a tight space. At the fallback
// rate, 10 degrees takes over two 100 ms controller ticks.
const minSearchLookDegrees = 10

// Cover the 500ms MOVE lease, braking at 1 rad/s² and 0.05rad tolerance.
const lookStopMargin = sitenav.TurnStoppingAngle

// Clearance must cover the command lease and braking from the commanded rate.
// The odometry overshoot rejection remains independent of this larger sweep.
func turnClearanceAngle(speed float64) float64 {
	return speed*.5 + speed*speed/2 + .05
}

func (r *SiteRobot) Look(sequence uint64, direction int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	r.commandSequence = sequence
	return r.lookLocked(direction)
}

func (r *SiteRobot) lookLocked(direction int) error {
	return r.startLookLocked(direction, lookAngle, lookSpeed, nil)
}

func (r *SiteRobot) lookGridLocked(departure *sitenav.Departure) sitenav.Grid {
	if r.strictMeasuredFloor {
		// Search may leave the enabled starting footprint's LiDAR blind spot,
		// but may not turn into unobserved floor outside that fixed footprint.
		// Object approach keeps its separate, fully measured navigation policy.
		return r.observed.Grid.WithDeparture(departure)
	}
	return r.navigationGridLocked(departure)
}

// clearLookDirection returns the requested direction if the full sweep is clear.
// An automatic look checks both directions before giving up that angle.
func clearLookDirection(grid sitenav.Grid, pose sitenav.Pose, direction int, angle, speed float64) int {
	sweep := angle + turnClearanceAngle(speed)
	for _, side := range [...]int{1, -1} {
		if (direction == 0 || side == direction) && grid.Turn(pose.Position, pose.Yaw, pose.Yaw+float64(side)*sweep) {
			return side
		}
	}
	return 0
}

// The grid samples each sweep at different headings. A shorter sweep can
// touch a conservatively padded cell that a longer sweep clears.
func fitSearchLook(grid sitenav.Grid, pose sitenav.Pose, direction int) (int, float64) {
	if side := clearLookDirection(grid, pose, direction, lookAngle, lookSpeed); side != 0 {
		return side, lookAngle
	}
	const degree = math.Pi / 180
	for degrees := int(math.Round(lookAngle/degree)) - 1; degrees >= minSearchLookDegrees; degrees-- {
		angle := float64(degrees) * degree
		if side := clearLookDirection(grid, pose, direction, angle, lookSpeed); side != 0 {
			return side, angle
		}
	}
	return 0, 0
}

// Use the same rate and stopping sweep when evaluating a retreat endpoint
// and when starting the turn from the resulting camera viewpoint.
func planSearchLook(grid sitenav.Grid, pose sitenav.Pose, direction int) (int, float64, float64) {
	if side := clearLookDirection(grid, pose, direction, lookAngle, searchTurnSpeed); side != 0 {
		return side, lookAngle, searchTurnSpeed
	}
	side, angle := fitSearchLook(grid, pose, direction)
	return side, angle, lookSpeed
}

func (r *SiteRobot) startLookLocked(direction int, angle, speed float64, owner *LocalizationSearchOwner) error {
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	if direction != -1 && direction != 0 && direction != 1 {
		return errors.New("Choose left or right for a 60-degree look turn.")
	}
	now := time.Now()
	if r.closed || r.ctx.Err() != nil || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	if err := r.discoveryReadinessLocked(now); err != nil {
		return err
	}
	p := r.observed.Pose
	departure := r.departureLocked(now)
	grid := r.lookGridLocked(departure)
	var side int
	var startFloor *sitenav.StartingTurnFloor
	if owner != nil {
		side, angle, speed = planSearchLook(grid, p, direction)
		// Freeze the initial occlusion before the first turn. Translation ends
		// this fallback, even if a later viewpoint has the same floor shadow.
		if r.allowUnobservedFloor && r.underBodyAllowance && r.discoveryHistory.starts == 0 {
			if owner.turnFloor == nil && p.Position.Distance(owner.startPosition) <= .01 {
				owner.turnFloor = r.observed.Grid.StartingTurnFloor(departure)
			}
			if side == 0 && owner.turnFloor != nil && r.observed.Grid.PlantedStance(departure) {
				startFloor = owner.turnFloor
				side, angle, speed = planSearchLook(r.observed.Grid.WithStartingTurnFloor(startFloor), p, direction)
			}
		}
	} else {
		side = clearLookDirection(grid, p, direction, angle, speed)
	}
	if side == 0 {
		if r.allowUnobservedFloor && !r.strictMeasuredFloor {
			return fmt.Errorf("%w: An obstacle or drop overlaps Go2's body during this turn.", ErrDiscoveryBlocked)
		}
		return fmt.Errorf("%w: Go2's body would cross an obstacle, drop or unobserved floor during this turn.", ErrDiscoveryBlocked)
	}
	direction = side
	target := p.Yaw + float64(direction)*angle
	r.clearMotionFailureLocked()
	r.lookState = 1
	r.lookDirection = direction
	r.lookTurn = &siteLookTurn{origin: p.Position, startYaw: p.Yaw, targetYaw: target, direction: float64(direction), speed: speed, progressYaw: p.Yaw, progressAt: now, startFloor: startFloor}
	r.departure = departure
	r.route = nil
	r.preview = nil
	r.localizations = nil
	r.started = now
	r.moving = true
	r.message = fmt.Sprintf("Turning %.0f°", angle*180/math.Pi)
	return nil
}

func (r *SiteRobot) stepLookLocked(now time.Time) {
	turn := r.lookTurn
	p := r.observed.Pose
	progress := math.Remainder(p.Yaw-turn.startYaw, 2*math.Pi) * turn.direction
	if p.Position.Distance(turn.origin) > .08 || progress < -.08 || progress > math.Abs(turn.targetYaw-turn.startYaw)+lookStopMargin {
		r.message = "Look turn stopped: unexpected drift or rotation."
		r.stopLocked()
		return
	}
	remaining := (turn.targetYaw - p.Yaw) * turn.direction
	// Use wrapped angles at the odometry +/-pi boundary.
	remaining = math.Remainder(remaining, 2*math.Pi)
	if remaining <= .025 {
		r.lookState = 2
		r.message = "Look turn finished. Matching the new view."
		r.stopLocked()
		return
	}
	if now.Sub(r.started) > 8*time.Second || now.Sub(turn.progressAt) > 2*time.Second {
		r.message = "Look turn stopped: no timely rotation progress."
		r.stopLocked()
		return
	}
	if math.Abs(math.Remainder(p.Yaw-turn.progressYaw, 2*math.Pi)) >= .025 {
		turn.progressYaw = p.Yaw
		turn.progressAt = now
	}
	var grid sitenav.Grid
	if turn.startFloor != nil {
		grid = r.observed.Grid.WithStartingTurnFloor(turn.startFloor)
	} else {
		grid = r.lookGridLocked(r.departure)
	}
	if !grid.Turn(p.Position, p.Yaw, p.Yaw+turn.direction*(remaining+turnClearanceAngle(turn.speed))) {
		r.message = "Look turn stopped: the scan marks an obstacle or drop in the turning footprint."
		if !r.allowUnobservedFloor || r.strictMeasuredFloor {
			r.message = "Look turn stopped: the scan marks blocked or unobserved floor in the turning footprint."
		}
		r.stopForObservationLossLocked()
		return
	}
	if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, 0, turn.direction*turn.speed); err != nil {
		r.message = siteCommandFailure("Look turn command", err)
		r.stopLocked()
	}
}
