package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// A look turn is explicit, bounded and independent of the unconfirmed site
// transform. Clearance is evaluated in the live odometry frame throughout.
type siteLookTurn struct {
	search                         *localizationMotion
	measurement                    *SearchTurnMeasurement
	origin                         sitenav.Point
	startYaw, targetYaw, direction float64
	speed                          float64
	progressYaw                    float64
	progressAt                     time.Time
	startFloor                     *sitenav.StanceFloor
	singleLease                    bool
	acknowledgedAt                 time.Time
	epoch                          uint64
	driftStop                      bool // translation drift only; never permits more motion
}

// LocalizationTurnCount is the number of nominal 60-degree steps in a full rotation.
const LocalizationTurnCount = 6

const lookAngle = 2 * math.Pi / LocalizationTurnCount

// Use the navigation turning rate. The previous 0.5 rad/s look rate was
// rejected on hardware; stop at the bounded angle instead of tapering.
const lookSpeed = sitenav.TurningSpeed
const searchTurnSpeed = 1.0

// Shorten the requested angle when a full look lacks stopping room.
const minSearchLookDegrees = 10

// Cover the 500ms MOVE lease, braking at 1 rad/s² and 0.05rad tolerance.
const lookStopMargin = sitenav.TurnStoppingAngle

// Clearance must cover the command lease and braking from the commanded rate.
// The odometry overshoot rejection remains independent of this larger sweep.
func turnClearanceAngle(speed float64) float64 {
	return speed*unitree.MoveLease.Seconds() + speed*speed/2 + .05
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
	return r.startLookLocked(direction, lookAngle, searchTurnSpeed, nil, false)
}

func (r *SiteRobot) lookGridLocked(departure *sitenav.Departure, search *localizationMotion) sitenav.Grid {
	if search != nil {
		return r.searchGridLocked(departure, search)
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
func fitSearchLook(grid sitenav.Grid, pose sitenav.Pose, direction int, speed float64) (int, float64) {
	const degree = math.Pi / 180
	for degrees := int(math.Round(lookAngle / degree)); degrees >= minSearchLookDegrees; degrees-- {
		angle := float64(degrees) * degree
		if side := clearLookDirection(grid, pose, direction, angle, speed); side != 0 {
			return side, angle
		}
	}
	return 0, 0
}

// Use the same rate and stopping sweep when evaluating a retreat endpoint
// and when starting the turn from the resulting camera viewpoint.
func planSearchLook(grid sitenav.Grid, pose sitenav.Pose, direction int, speed float64) (int, float64, float64) {
	side, angle := fitSearchLook(grid, pose, direction, speed)
	return side, angle, speed
}

// Select the dispatched rate before checking any proposed turn footprint.
// Legacy hardware keeps its existing requested rates.
func (r *SiteRobot) effectiveLookSpeed(requested float64) float64 {
	if r.observationProfile != nil {
		return math.Min(requested, r.turningSpeed())
	}
	return requested
}

func (r *SiteRobot) startLookLocked(direction int, angle, speed float64, search *localizationMotion, allowSingleLease bool) error {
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
	if departure != nil && search != nil {
		departure.SearchStart = search.startFloor
	}
	grid := r.lookGridLocked(departure, search)
	speed = r.effectiveLookSpeed(speed)
	var side int
	singleLease := false
	var startFloor *sitenav.StanceFloor
	if search != nil {
		// On an automatic retry, prefer the other side if the last look
		// lost clearance here. Both sides still pass the full live sweep.
		if direction == 0 {
			if retry := search.retryLookSide(p); retry != 0 {
				side, angle, speed = planSearchLook(grid, p, retry, speed)
			}
		}
		if side == 0 {
			side, angle, speed = planSearchLook(grid, p, direction, speed)
		}
		floor := search.stationaryTurnFloor(departure)
		if side == 0 && floor != nil {
			side, angle, speed = planSearchLook(r.observed.Grid.WithStanceFloor(floor), p, direction, speed)
			if side != 0 {
				startFloor = floor
			}
		}
		if side == 0 && allowSingleLease {
			// A renewable turn must reserve braking room after its target.
			// A single MOVE can use only one lease, including when the twin
			// disappears. Check that entire sweep before choosing this mode.
			side = clearLookDirection(grid, p, direction, 0, speed)
			if side == 0 && floor != nil {
				side = clearLookDirection(r.observed.Grid.WithStanceFloor(floor), p, direction, 0, speed)
				startFloor = floor
			}
			if side != 0 {
				singleLease = true
				angle = 20 * math.Pi / 180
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
	r.lookTurn = &siteLookTurn{search: search, origin: p.Position, startYaw: p.Yaw, targetYaw: target, direction: float64(direction), speed: speed, progressYaw: p.Yaw, progressAt: now, startFloor: startFloor, singleLease: singleLease, epoch: r.poseEpoch}
	if search != nil {
		r.lookTurn.measurement = search.beginTurn("look", p, target, float64(side)*speed)
	}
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
		turn.driftStop = p.Position.Distance(turn.origin) > .08 && turn.epoch == r.poseEpoch &&
			progress >= 0 && progress <= math.Abs(turn.targetYaw-turn.startYaw)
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
	if now.Sub(r.started) > r.lookTimeBudget() || now.Sub(turn.progressAt) > 2*time.Second {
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
		grid = r.observed.Grid.WithStanceFloor(turn.startFloor)
	} else {
		grid = r.lookGridLocked(r.departure, turn.search)
	}
	cells := sitenav.ClearanceCells{}
	sweep := remaining + turnClearanceAngle(turn.speed)
	if turn.singleLease {
		sweep = turnClearanceAngle(turn.speed)
		if !turn.acknowledgedAt.IsZero() {
			if now.Sub(turn.acknowledgedAt).Seconds() >= math.Abs(turn.targetYaw-turn.startYaw)/turn.speed {
				r.message = "Stopped after one turn command. Checking the measured heading."
				r.stopForReplanLocked()
				return
			}
			// Only subtract lease time already elapsed at this pose's capture
			// AND arrival. A late pose cannot shorten its required clearance.
			elapsed := min(p.Captured.Sub(turn.acknowledgedAt), p.Received.Sub(turn.acknowledgedAt))
			sweep -= turn.speed * min(unitree.MoveLease, max(time.Duration(0), elapsed)).Seconds()
		}
	}
	if !grid.CheckTurnCells(p.Position, p.Yaw, p.Yaw+turn.direction*sweep, 0, &cells) {
		if turn.measurement != nil {
			turn.measurement.Blocker = &cells
		}
		r.message = "Look turn stopped: the scan marks an obstacle or drop in the turning footprint."
		if !r.allowUnobservedFloor || r.strictMeasuredFloor {
			r.message = "Look turn stopped: the scan marks blocked or unobserved floor in the turning footprint."
		}
		r.message += cells.HeightMessage()
		r.stopForReplanLocked()
		return
	}
	if turn.singleLease && !turn.acknowledgedAt.IsZero() {
		return
	}
	if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, 0, turn.direction*turn.speed); err != nil {
		r.message = siteCommandFailure("Look turn command", err)
		r.stopLocked()
	} else if turn.singleLease {
		turn.acknowledgedAt = time.Now()
	}
}
