package twinrobot

import (
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// localizationMotion keeps clearance tied to the measured viewpoints of one
// search. The caller supplies its own command ordering and operator heartbeat.
type localizationMotion struct {
	robot          *SiteRobot
	positionSearch bool
	epoch          uint64
	startFloor     *sitenav.StanceFloor
	turnFloor      *sitenav.StanceFloor
	turnViewpoint  int
	turns          []*SearchTurnMeasurement
}

// Use the operator's floor setting for position search. Object searches and
// surveys keep their measured-floor policy.
func (o *localizationMotion) permitsUnknown(r *SiteRobot) bool {
	return o != nil && o.positionSearch && r.allowUnobservedFloor
}

func (r *SiteRobot) searchGridLocked(d *sitenav.Departure, search *localizationMotion) sitenav.Grid {
	grid := r.observed.DepartureGrid(d)
	if search.permitsUnknown(r) {
		// Two metres covers the viewpoint, braking distance and padded body.
		return grid.WithUnobservedFloorWithin(r.observed.Pose.Position, 2)
	}
	return grid
}

// Starting the observer can precede its first odometry packet. Anchor once,
// before any owned motion, when both the pose and floor scan are fresh.
func (o *localizationMotion) observeStartLocked() {
	r := o.robot
	if o.startFloor == nil && r.underBodyAllowance && r.allowUnobservedFloor && r.discoveryReadinessLocked(time.Now()) == nil {
		o.startFloor = r.observed.Grid.SearchStartFloor(r.observed.Pose)
	}
}

// Freeze one turn allowance per stationary viewpoint. Failed translations
// and backtracks do not establish a new viewpoint.
func (o *localizationMotion) stationaryTurnFloor(d *sitenav.Departure) *sitenav.StanceFloor {
	r := o.robot
	g, h := r.observed.Grid, r.discoveryHistory
	if len(h.visited) < 2 || !r.allowUnobservedFloor || !g.PlantedStance(d) || h.leftViewpoint || h.blockedApproach != nil {
		return nil
	}
	viewpoint := len(h.visited) - 1
	anchor := h.visited[viewpoint]
	if viewpoint != o.turnViewpoint {
		o.turnFloor = nil
		o.turnViewpoint = viewpoint
	}
	distance := r.observed.Pose.Position.Distance(anchor)
	if o.turnFloor == nil && distance <= .01 {
		o.turnFloor = g.ViewpointTurnFloor(d)
	}
	if distance > .08 {
		return nil
	}
	return o.turnFloor
}

func (o *localizationMotion) lookLocked(direction int, allowSingleLease bool) error {
	r := o.robot
	r.strictMeasuredFloor = !o.permitsUnknown(r)
	if err := r.startLookLocked(direction, lookAngle, searchTurnSpeed, o, allowSingleLease); err != nil {
		r.strictMeasuredFloor = false
		return err
	}
	return nil
}

func (o *localizationMotion) stepLocked(root uint64, sighting *sitenav.Point, trace *ViewpointDecision, sideOnly bool) error {
	r := o.robot
	if err := r.discoveryStepLocked(root, searchTurnSpeed, sighting, o, trace, sideOnly); err != nil {
		return err
	}
	// A discovery turn can stop before its first forward command. Keep the
	// original stance fixed if the search needs to look again from here.
	if r.discoveryMove.turning {
		o.stationaryTurnFloor(r.departure)
		move := r.discoveryMove
		move.measurement = o.beginTurn("viewpoint", r.observed.Pose, move.yaw, move.turnDirection*move.turnSpeed)
	}
	return nil
}

// SearchMotion dispatches the turns and translations of a position search.
type SearchMotion interface {
	Look(sequence uint64, direction int) error
	DiscoveryStep(sequence, root uint64) error
	RecoverySidestep(sequence, root uint64) error
}

type desktopSearchMotion struct {
	localizationMotion
	root    uint64
	started bool
}

// NewDesktopSearchMotion keeps the desktop command sequence and polling lease.
func (r *SiteRobot) NewDesktopSearchMotion(root uint64) SearchMotion {
	r.mu.Lock()
	defer r.mu.Unlock()
	search := &desktopSearchMotion{
		localizationMotion: localizationMotion{robot: r, epoch: r.poseEpoch, positionSearch: true},
		root:               root,
	}
	if !r.moving && !r.stopUnconfirmed {
		search.observeStartLocked()
	}
	return search
}

// RetryUnconfirmedStop only acts while this desktop search still owns the
// command sequence. A delayed retry cannot interrupt a newer operator command.
func (s *desktopSearchMotion) RetryUnconfirmedStop(sequence uint64) {
	r := s.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopUnconfirmed || r.closed || r.ctx.Err() != nil || r.intentActive || r.moving ||
		r.poseEpoch != s.epoch || sequence <= r.commandSequence {
		return
	}
	r.commandSequence = sequence
	if r.stopLocked() == nil {
		r.message = "Stopped"
	}
}

func (s *desktopSearchMotion) nextLocked(sequence uint64) error {
	r := s.robot
	if sequence <= r.commandSequence || r.poseEpoch != s.epoch {
		return ErrLocalizationSearchSuperseded
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		return errors.New("Wait for Go2 to stop before starting another search movement.")
	}
	if !s.started {
		r.discoveryHistory = discoveryHistory{}
		s.started = true
	}
	s.observeStartLocked()
	return nil
}

func (s *desktopSearchMotion) Look(sequence uint64, direction int) error {
	s.robot.mu.Lock()
	defer s.robot.mu.Unlock()
	if err := s.nextLocked(sequence); err != nil {
		return err
	}
	return s.lookLocked(direction, true)
}

func (s *desktopSearchMotion) DiscoveryStep(sequence, root uint64) error {
	return s.discoveryStep(sequence, root, false)
}

func (s *desktopSearchMotion) RecoverySidestep(sequence, root uint64) error {
	return s.discoveryStep(sequence, root, true)
}

func (s *desktopSearchMotion) discoveryStep(sequence, root uint64, sideOnly bool) error {
	s.robot.mu.Lock()
	defer s.robot.mu.Unlock()
	if root != s.root {
		return ErrLocalizationSearchSuperseded
	}
	if err := s.nextLocked(sequence); err != nil {
		return err
	}
	return s.stepLocked(root, nil, nil, sideOnly)
}
