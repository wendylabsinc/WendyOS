package twinrobot

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const discoveryDistance = .4 // preferred viewpoint distance, not a required motion
// Preserve the hardware-tested Go2 walking rate for discovery too. Do not
// lower, taper or special-case this speed to fit a smaller observed floor patch:
// the SDK can ignore slower commands. Changes require an explicit user request
// and validation on a real Go2. Adjust the path or stopping plan instead,
// retaining full clearance.
const discoverySpeed = sitenav.WalkingSpeed
const discoveryReverseTolerance = .05 // metres behind the start of a straight leg
const discoveryHeadingTolerance = .1  // radians
const discoveryMargin = .10           // 6 cm lateral drift plus the footprint swept by 0.1 rad yaw drift

// ErrDiscoveryBlocked identifies preflight clearance loss for a viewpoint or
// look turn. A search can wait for new measurements and recheck the full path.
var ErrDiscoveryBlocked = errors.New("no clear path to a new viewpoint")

// The turn stopped at its target but the straight leg lost live clearance.
var errSettledClearance = errors.New("Discovery stopped after turning")

type discoveryMove struct {
	tracking                    g1DiscoveryTracking
	escape                      *sitenav.TranslationDeparture
	sidestep                    int                 // +1 body left, -1 body right; yaw remains fixed.
	nextView                    *sitenav.Point      // final viewpoint after an intermediate stop
	search                      *localizationMotion // owns the floor policy and turn measurements
	canReplanTurn               bool                // one fresh plan before the first forward command
	waitingAtBend               bool
	settlingSidestep            bool
	firstLateralAt              time.Time
	checkArrival                bool
	measurement                 *SearchTurnMeasurement
	origin, target              sitenav.Point
	yaw, progress               float64
	progressAt, progressCapture time.Time
	epoch                       uint64
	relativeSpeed               float64 // signed speed for a direct, odometry-measured walk
	backtrack, sentForward      bool
	turning                     bool
	turnSpeed                   float64
	startYaw, turnDirection     float64
	turnStopping, turnPulse     bool
	turnStopAt, turnSampleAt    time.Time
	turnSampleYaw               float64
	turnSamplePosition          sitenav.Point
	turnDrift                   float64 // peak displacement after aborting a viewpoint turn
	driftStop                   bool    // numeric drift guard only; never permits more motion
}

type discoveryHistory struct {
	root, epoch     uint64
	starts          int
	leftViewpoint   bool // sent a forward command since the last reached viewpoint
	visited         []sitenav.Point
	blockedApproach *approachSegment
	abortedSide     int
	abortedSidePose sitenav.Pose
}

// DiscoveryStep gathers a translated view before room alignment is known. It
// uses live odometry independently of any candidate room transform.
func (r *SiteRobot) DiscoveryStep(sequence, root uint64) error {
	return r.discoveryStep(sequence, root, false)
}

func (r *SiteRobot) RecoverySidestep(sequence, root uint64) error {
	return r.discoveryStep(sequence, root, true)
}

func (r *SiteRobot) discoveryStep(sequence, root uint64, sideOnly bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	r.commandSequence = sequence
	return r.discoveryStepLocked(root, searchTurnSpeed, nil, nil, nil, sideOnly)
}

// A fresh scan with insufficient floor can still support stationary localization.
func (r *SiteRobot) discoveryReadinessLocked(now time.Time) error {
	if err := r.observed.MeasurementsReady(now); err != nil {
		return fmt.Errorf("%w: %v", ErrObservationUnavailable, err)
	}
	if r.observed.FloorFault != "" {
		return fmt.Errorf("%w: %s", ErrDiscoveryBlocked, r.observed.FloorFault)
	}
	return nil
}

func (r *SiteRobot) discoveryStepLocked(root uint64, turnSpeed float64, sighting *sitenav.Point, search *localizationMotion, trace *ViewpointDecision, sideOnly bool) (result error) {
	if r.observationProfile != nil {
		turnSpeed = math.Min(turnSpeed, r.turningSpeed())
	}
	if r.capture != nil {
		defer func() {
			event := map[string]any{"root": root, "sequence": r.commandSequence, "sideOnly": sideOnly}
			if result != nil {
				event["reason"] = result.Error()
			} else if move := r.discoveryMove; move != nil {
				event["target"], event["sidestep"], event["backtrack"] = move.target, move.sidestep, move.backtrack
			}
			r.capture.Event(r.serial, "viewpoint", event)
		}()
	}
	if r.moving || r.stopUnconfirmed {
		return errors.New("Stop Go2 before gathering another viewpoint.")
	}
	now := time.Now()
	if r.closed || r.ctx.Err() != nil || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	if err := r.discoveryReadinessLocked(now); err != nil {
		return err
	}
	p := r.observed.Pose
	if r.discoveryHistory.root != root || len(r.discoveryHistory.visited) == 0 {
		r.discoveryHistory = discoveryHistory{root: root, epoch: r.poseEpoch, visited: []sitenav.Point{p.Position}}
	}
	history := &r.discoveryHistory
	if history.epoch != r.poseEpoch {
		return errors.New("Go2 odometry changed during discovery. Start a new search.")
	}
	if history.starts >= 3 {
		return fmt.Errorf("%w: the search has reached its three-viewpoint movement limit", ErrDiscoveryBlocked)
	}
	departure := r.departureLocked(now)
	if departure != nil && search != nil {
		departure.SearchStart = search.startFloor
	}
	grid := r.searchGridLocked(departure, search)
	if trace != nil {
		trace.ScanReceived = r.observed.CloudReceived
		trace.ScanCaptured = r.observed.CloudCapture
		trace.Pose = p
		trace.FloorHeight = r.observed.FloorHeight
		// Include the viewpoint distance, braking room and padded body.
		snapshot := grid.ViewpointSnapshot(p.Position, 2, r.observed.Grid)
		trace.Grid = &snapshot
	}
	var move *discoveryMove
	var err error
	if sideOnly {
		planner := discoveryPlanner{grid: grid, history: *history, turnSpeed: turnSpeed}
		move, err = planner.sideView(p, trace, recoverySidestep)
	} else {
		move, err = planDiscoveryView(grid, p, *history, turnSpeed, sighting, trace)
	}
	if err != nil && search != nil && search.positionSearch && sighting == nil {
		planner := discoveryPlanner{grid: grid, history: *history, turnSpeed: turnSpeed}
		move = planner.escapeView(p, trace, sideOnly)
	}
	if move == nil {
		return fmt.Errorf("%w: %v", ErrDiscoveryBlocked, err)
	}
	if err := r.preflightG1DiscoveryLocked(move); err != nil {
		return err
	}
	r.clearMotionFailureLocked()
	history.starts++
	move.search = search
	move.progressAt = now
	move.epoch = r.poseEpoch
	r.discoveryMove = move
	r.discoveryState = 1
	r.departure = departure
	r.route, r.preview, r.localizations = nil, nil, nil
	r.started = now
	r.moving = true
	r.message = "Discovery: moving to a nearby viewpoint"
	return nil
}

// Sample bounded turn-and-advance trajectories in the live odometry grid. A
// viewpoint needs separation from earlier samples, not an exact forward target.
// Use the same swept-body geometry as waypoint navigation, without requiring a
// site alignment.
func planDiscoveryView(grid sitenav.Grid, pose sitenav.Pose, history discoveryHistory, turnSpeed float64, sighting *sitenav.Point, trace *ViewpointDecision) (*discoveryMove, error) {
	// Prefer the smallest clear turn. A viewpoint between the 30-degree
	// headings can avoid accumulating drift during a longer rotation.
	angles := []float64{0}
	for degrees := 15; degrees <= 90; degrees += 15 {
		angle := float64(degrees) * math.Pi / 180
		angles = append(angles, angle, -angle)
	}
	if sighting != nil {
		bearing := sitenav.Heading(pose.Position, *sighting) - pose.Yaw
		sort.SliceStable(angles, func(i, j int) bool {
			return math.Abs(math.Remainder(angles[i]-bearing, 2*math.Pi)) < math.Abs(math.Remainder(angles[j]-bearing, 2*math.Pi))
		})
	}
	// Keep the original single-leg choice when a live scan covers only the
	// departure. Prefer a route with measured braking room through arrival.
	planner := discoveryPlanner{grid: grid, history: history, turnSpeed: turnSpeed, sighting: sighting}
	direct, err := planner.straightView(pose, angles, []float64{discoveryDistance, .6, .3}, trace)
	if sighting != nil {
		return direct, err
	}
	// A sidestep can preserve the view while moving away from nearby clutter
	// or avoiding a large turn.
	if direct != nil && direct.checkArrival {
		if direct.turning {
			mode := awayFromBlockedSide
			if math.Abs(math.Remainder(direct.yaw-pose.Yaw, 2*math.Pi)) >= math.Pi/3 {
				mode = anySidestep
			}
			if side, _ := planner.sideView(pose, trace, mode); side != nil {
				return side, nil
			}
			direct = planner.centerClearHeading(pose, direct)
			direct.canReplanTurn = true
		}
		trace.candidate(direct.yaw-pose.Yaw, direct.origin.Distance(direct.target), "selected", sitenav.ClearanceCells{})
		return direct, nil
	}
	if move := planner.viaBend(pose, angles); move != nil {
		trace.candidate(move.yaw-pose.Yaw, move.origin.Distance(move.target), "selected bend", sitenav.ClearanceCells{})
		return move, nil
	}
	// A side corridor with braking room through arrival is preferable to a
	// forward attempt whose stopping clearance already runs out ahead.
	side, sideErr := planner.sideView(pose, trace, anySidestep)
	if side != nil {
		return side, nil
	}
	if direct != nil {
		trace.candidate(direct.yaw-pose.Yaw, direct.origin.Distance(direct.target), "selected", sitenav.ClearanceCells{})
	}
	if direct == nil && err != nil {
		return nil, fmt.Errorf("%w. %v", err, sideErr)
	}
	return direct, err
}

type discoveryPlanner struct {
	grid      sitenav.Grid
	history   discoveryHistory
	turnSpeed float64
	sighting  *sitenav.Point
}

func (p discoveryPlanner) viewpointRejection(start, target sitenav.Point) string {
	if p.history.blockedApproach.enters(start, target) {
		return "the next viewpoint returns to the blocked approach"
	}
	if target.Distance(p.history.visited[0]) > 1.3 {
		return "the next viewpoint would exceed the 1.3 m discovery radius"
	}
	for _, previous := range p.history.visited {
		if target.Distance(previous) < .25 {
			return "the next viewpoint is too close to a previously visited position"
		}
	}
	return ""
}

func newDiscoveryLeg(pose sitenav.Pose, target sitenav.Point, angle, turnSpeed float64) *discoveryMove {
	return &discoveryMove{origin: pose.Position, target: target, startYaw: pose.Yaw, yaw: pose.Yaw + angle,
		turning: angle != 0, turnSpeed: turnSpeed, turnDirection: math.Copysign(1, angle)}
}

func (p discoveryPlanner) straightView(pose sitenav.Pose, angles, distances []float64, trace *ViewpointDecision) (*discoveryMove, error) {
	var lastErr error
	var partial *discoveryMove
	for _, angle := range angles {
		yaw := pose.Yaw + angle
		var cells sitenav.ClearanceCells
		var evidence *sitenav.ClearanceCells
		if trace != nil {
			evidence = &cells
		}
		if angle != 0 && !p.grid.CheckTurnCells(pose.Position, pose.Yaw, yaw+math.Copysign(turnClearanceAngle(p.turnSpeed), angle), discoveryMargin, evidence) {
			trace.candidate(angle, 0, "turn blocked", cells)
			continue
		}
		for _, distance := range distances {
			target := sitenav.Point{X: pose.Position.X + math.Cos(yaw)*distance, Y: pose.Position.Y + math.Sin(yaw)*distance}
			if p.sighting != nil && (target.Distance(*p.sighting) < .9 || target.Distance(*p.sighting) >= pose.Position.Distance(*p.sighting)) {
				trace.candidate(angle, distance, "outside sighting approach", cells)
				continue
			}
			if reason := p.viewpointRejection(pose.Position, target); reason != "" {
				lastErr = errors.New(reason)
				trace.candidate(angle, distance, reason, cells)
				continue
			}
			cells = sitenav.ClearanceCells{}
			if err := discoveryLegClearance(p.grid, pose, target, yaw, discoverySpeed, sitenav.Departure{Position: pose.Position, Yaw: yaw}, evidence); err != nil {
				trace.candidate(angle, distance, err.Error(), cells)
				lastErr = err
				continue
			}
			move := newDiscoveryLeg(pose, target, angle, p.turnSpeed)
			if p.sighting != nil {
				trace.candidate(angle, distance, "selected", cells)
				return move, nil
			}
			if !discoveryArrivalClear(p.grid, pose.Position, target, yaw, &cells) {
				trace.candidate(angle, distance, "limited stopping room near arrival", cells)
				lastErr = errors.New("insufficient stopping room near the viewpoint")
				if cells.Occupied == nil && partial == nil {
					partial = move
				}
				continue
			}
			move.checkArrival = true
			trace.candidate(angle, distance, "clear", cells)
			return move, nil
		}
	}
	if partial != nil {
		return partial, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no nearby viewpoint has room for Go2's footprint and turn")
	}
	return nil, lastErr
}

func discoveryClearanceError(grid sitenav.Grid, start, target sitenav.Point, yaw float64) error {
	return discoveryClearanceErrorAtSpeed(grid, start, target, yaw, discoverySpeed, yaw)
}

func discoveryMoveSpeed(move *discoveryMove) float64 {
	if move.sidestep != 0 {
		return discoveryLateralSpeed
	}
	if move.backtrack || move.escape != nil {
		return backtrackSpeed
	}
	if move.relativeSpeed != 0 {
		return move.relativeSpeed
	}
	return discoverySpeed
}

func discoveryClearanceErrorAtSpeed(grid sitenav.Grid, start, target sitenav.Point, yaw, speed, bodyYaw float64) error {
	pose := sitenav.Pose{Position: start, Yaw: bodyYaw}
	return discoveryLegClearance(grid, pose, target, yaw, speed, sitenav.Departure{Position: start, Yaw: yaw}, nil)
}

// A forward command can drift back and yaw within the watchdog tolerances.
// Even then, its rear corners cannot reach behind this fixed line. Project the
// whole grid cell onto the leg axis so a missing corner still blocks the move.
func forwardFloorRequired(leg sitenav.Departure) func(sitenav.Point) bool {
	s, c := math.Sincos(leg.Yaw)
	rearReach := sitenav.HalfLength + sitenav.Clearance + discoveryReverseTolerance +
		(sitenav.HalfWidth+sitenav.Clearance)*math.Sin(discoveryHeadingTolerance)
	cellReach := sitenav.CellSize / 2 * (math.Abs(c) + math.Abs(s))
	return func(center sitenav.Point) bool {
		forward := (center.X-leg.Position.X)*c + (center.Y-leg.Position.Y)*s
		return forward+cellReach >= -rearReach
	}
}

func discoveryLegClearance(grid sitenav.Grid, pose sitenav.Pose, target sitenav.Point, yaw, speed float64, leg sitenav.Departure, evidence *sitenav.ClearanceCells) error {
	start := pose.Position
	// Check the target and the stopping horizon from the current pose. Repeat
	// before every command, as waypoint navigation does; do not add another
	// full stopping distance beyond a viewpoint we may never need to reach.
	horizon := grid.StoppingDistance(speed, 0)
	distance := math.Copysign(math.Max(start.Distance(target), horizon), speed)
	end := sitenav.Point{X: start.X + math.Cos(yaw)*distance, Y: start.Y + math.Sin(yaw)*distance}
	if !start.Valid() || !end.Valid() || math.IsNaN(yaw) || math.IsInf(yaw, 0) {
		return errors.New("The movement or stopping area has an invalid map pose.")
	}
	var requiresFloor func(sitenav.Point) bool
	if speed > 0 && leg.Position.Valid() && !math.IsNaN(leg.Yaw) && !math.IsInf(leg.Yaw, 0) {
		requiresFloor = forwardFloorRequired(leg)
	}
	if evidence == nil {
		evidence = &sitenav.ClearanceCells{}
	}
	clear, gap := grid.CheckTranslationCells(start, end, yaw, discoveryMargin, requiresFloor, evidence)
	if clear {
		return nil
	}
	if gap != nil {
		dx, dy := gap.X-start.X, gap.Y-start.Y
		forward, left := dx*math.Cos(pose.Yaw)+dy*math.Sin(pose.Yaw), -dx*math.Sin(pose.Yaw)+dy*math.Cos(pose.Yaw)
		along, side := "ahead", "left"
		if forward < 0 {
			along = "behind"
		}
		if left < 0 {
			side = "right"
		}
		err := fmt.Errorf("LiDAR has not observed all the floor in the movement and stopping area, including the safety margin. The nearest floor gap is %.2f m %s and %.2f m %s of Go2's body center.%s", math.Abs(forward), along, math.Abs(left), side, evidence.HeightMessage())
		if evidence.Occupied == nil {
			return walkFloorGap{err}
		}
		return err
	}
	return errors.New("An obstacle or drop overlaps the movement or stopping area, including the safety margin." + evidence.HeightMessage())
}

func (r *SiteRobot) stepDiscoveryLocked(now time.Time) {
	r.captureDiscoveryDiagnosticsLocked(now, "")
	move := r.discoveryMove
	p := r.observed.Pose
	operation := move.operation()
	if now.Sub(r.started) > r.discoveryTimeBudget() || move.epoch != r.poseEpoch {
		var faults []string
		if now.Sub(r.started) > r.discoveryTimeBudget() {
			faults = append(faults, fmt.Sprintf("movement elapsed %.2f s exceeds %.2f s", now.Sub(r.started).Seconds(), r.discoveryTimeBudget().Seconds()))
		}
		if move.epoch != r.poseEpoch {
			faults = append(faults, fmt.Sprintf("odometry epoch changed from %d to %d", move.epoch, r.poseEpoch))
		}
		r.message = operation + " stopped: " + strings.Join(faults, "; ") + "."
		r.stopLocked()
		return
	}
	if move.turning {
		r.stepDiscoveryTurnLocked(now)
		return
	}
	distance := move.origin.Distance(move.target)
	dx, dy := p.Position.X-move.origin.X, p.Position.Y-move.origin.Y
	travelYaw := move.yaw + float64(move.sidestep)*math.Pi/2
	progress := dx*math.Cos(travelYaw) + dy*math.Sin(travelYaw)
	speed := discoveryMoveSpeed(move)
	if r.observationProfile != nil {
		speed = math.Copysign(math.Min(math.Abs(speed), r.walkingSpeed()), speed)
	}
	if speed < 0 {
		progress = -progress
	}
	lateral := math.Abs(-dx*math.Sin(travelYaw) + dy*math.Cos(travelYaw))
	headingError := math.Abs(math.Remainder(p.Yaw-move.yaw, 2*math.Pi))
	arrived := progress >= distance-.025
	overshootLimit := .1
	settleSide := false
	if move.sidestep != 0 {
		overshootLimit = r.observed.Grid.StoppingDistance(0, discoveryLateralSpeed)
		// At 0.5 m/s² deceleration the body travels v² metres after braking.
		brake := distance-progress <= math.Min(.04, distance/4)
		if move.relativeSpeed == 0 {
			planner := discoveryPlanner{history: r.discoveryHistory}
			brake = distance-progress <= speed*speed && planner.viewpointRejection(move.origin, p.Position) == ""
		}
		settleSide = brake || arrived || lateral > .06 || headingError > discoveryHeadingTolerance || move.settlingSidestep
		if settleSide && progress <= distance+overshootLimit && r.settleSidestepLocked(now, progress, lateral, headingError) {
			return
		}
	}
	if lateral > .06 || headingError > discoveryHeadingTolerance || progress < -discoveryReverseTolerance || progress > distance+overshootLimit || settleSide {
		move.driftStop = (lateral > .06 || headingError > discoveryHeadingTolerance) &&
			progress >= -discoveryReverseTolerance && progress <= distance+overshootLimit
		// Retain the measured cause before stopLocked discards the move. A
		// later fresh pose cannot reconstruct which guard ended this attempt.
		var faults []string
		if lateral > .06 {
			faults = append(faults, fmt.Sprintf("lateral drift %.3f m exceeds 0.060 m", lateral))
		}
		if headingError > discoveryHeadingTolerance {
			faults = append(faults, fmt.Sprintf("heading drift %.3f rad exceeds 0.100 rad", headingError))
		}
		if progress < -discoveryReverseTolerance {
			faults = append(faults, fmt.Sprintf("reverse progress %.3f m exceeds 0.050 m", -progress))
		}
		if progress > distance+overshootLimit {
			faults = append(faults, fmt.Sprintf("overshoot %.3f m exceeds %.3f m", progress-distance, overshootLimit))
		}
		if len(faults) == 0 {
			faults = append(faults, "odometry did not confirm a sidestep within the checked corridor")
		}
		r.message = fmt.Sprintf("%s stopped: %s (progress %.3f/%.3f m; odometry epoch %d).", operation, strings.Join(faults, "; "), progress, distance, r.poseEpoch)
		r.stopLocked()
		return
	}
	if move.waitingAtBend {
		r.stepDiscoveryBendLocked(now, arrived)
		return
	}
	if r.stopForDiscoveryStallLocked(now, progress, distance, false) {
		return
	}
	grid := r.searchGridLocked(r.departure, move.search)
	if !arrived || speed < 0 {
		leg := sitenav.Departure{Position: move.origin, Yaw: move.yaw}
		var err error
		if move.escape != nil {
			var cells sitenav.ClearanceCells
			if !move.escapeClear(grid, p, &cells) {
				err = errors.New("The escape path or its stopping area lost clearance." + cells.HeightMessage())
			}
		} else if move.sidestep != 0 {
			err = sidestepClearance(grid, p, move.target, move.sidestep, nil)
		} else {
			err = discoveryLegClearance(grid, p, move.target, p.Yaw, speed, leg, nil)
		}
		if err != nil {
			r.message = operation + " stopped: " + err.Error()
			r.stopForReplanLocked()
			return
		}
	}
	// A bend is only 10 or 20 cm away. At walking speed even one more
	// 100 ms command adds 6.5 cm before braking and odometry delay.
	if move.nextView != nil && (arrived || move.sentForward) {
		if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
			r.message = siteCommandFailure("Discovery waypoint stop", err)
			r.stopLocked()
			return
		}
		move.waitingAtBend = true
		move.turnStopAt = time.Now()
		if now.After(move.turnStopAt) {
			move.turnStopAt = now
		}
		move.turnSampleAt = time.Time{}
		return
	}
	if arrived || move.backtrack && progress >= .05 && backtrackTurnRoom(grid, p.Position, p.Yaw, r.effectiveLookSpeed(searchTurnSpeed)) {
		r.finishDiscoveryLocked()
		return
	}
	forward, lateralSpeed := speed, 0.
	if move.sidestep != 0 {
		forward, lateralSpeed = 0, float64(move.sidestep)*speed
	}
	turn := 0.
	if r.g1Tracking() && move.escape == nil && !move.backtrack && speed > 0 {
		var err error
		forward, lateralSpeed, turn, err = r.g1DiscoveryCommandLocked(now, p, move, speed)
		if err != nil {
			r.message = operation + " stopped: " + err.Error()
			r.stopLocked()
			return
		}
	}
	commandErr := r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, forward, lateralSpeed, turn)
	if commandErr == nil {
		move.tracking.acceptVelocity(time.Now())
	}
	if commandErr != nil {
		r.message = siteCommandFailure(operation, commandErr)
		r.stopLocked()
	} else if move.sidestep != 0 {
		if move.firstLateralAt.IsZero() {
			move.firstLateralAt = now
		}
		if move.relativeSpeed == 0 {
			r.discoveryHistory.leftViewpoint = true
		}
		r.approachTrail = approachTrail{}
	} else if move.escape != nil {
		r.discoveryHistory.leftViewpoint = true
		r.approachTrail = approachTrail{}
	} else if speed > 0 && !move.sentForward {
		move.sentForward = true
		if move.relativeSpeed == 0 {
			r.discoveryHistory.leftViewpoint = true
		}
		r.approachTrail.record(p)
	}
}

func (r *SiteRobot) finishDiscoveryLocked() {
	move := r.discoveryMove
	r.discoveryState = 2
	if r.stopLocked() != nil {
		r.discoveryState = 3
		return
	}
	if move.backtrack {
		r.message = "Backtrack finished. Checking for a clear turn."
	} else if move.sidestep != 0 && move.relativeSpeed != 0 {
		r.message = "Sidestep distance reached."
	} else if move.relativeSpeed < 0 {
		r.message = "Backward distance reached."
	} else if move.relativeSpeed > 0 {
		r.message = "Forward distance reached."
	} else {
		r.discoveryHistory.visited = append(r.discoveryHistory.visited, r.observed.Pose.Position)
		r.discoveryHistory.leftViewpoint = false
		r.message = "New viewpoint reached. Gathering fresh observations."
	}
}

// Credit measured progress toward the goal before checking the stall deadline.
// Braking and settling can produce the latest useful yaw measurement. Resending
// a command, replaying a pose or rocking across the same angle cannot buy time.
func (r *SiteRobot) stopForDiscoveryStallLocked(now time.Time, progress, target float64, settled bool) bool {
	move, pose := r.discoveryMove, r.observed.Pose
	measured := math.Min(progress, target)
	afterStop := !move.turnStopping || (pose.Captured.After(move.turnStopAt) && pose.Received.After(move.turnStopAt))
	// Ready accepts small clock skew. Use capture time for sample ordering
	// and never let a future stamp extend the local watchdog.
	if afterStop && pose.Captured.After(move.progressAt) && pose.Captured.After(move.progressCapture) && sitenav.Fresh(pose.Captured, now) && measured-move.progress >= .025 {
		move.progress, move.progressCapture, move.progressAt = measured, pose.Captured, pose.Captured
		if move.progressAt.After(now) {
			move.progressAt = now
		}
	}
	stalled := now.Sub(move.progressAt)
	if stalled <= 2*time.Second {
		return false
	}
	if move.turnStopping && move.progress >= .025 {
		if settled {
			r.message = "Viewpoint turn stopped short. Replanning from the measured stationary pose."
			move.turnDrift = 0
			r.stopForReplanLocked()
			return true
		}
		// The turn already received STOP. Wait only for stationary evidence,
		// bounded from that acknowledgment, without sending another MOVE.
		if now.Sub(move.turnStopAt) <= 2*time.Second {
			return true
		}
	}
	operation := move.operation()
	phase := fmt.Sprintf("advancing, forward progress %.3f/%.3f m", progress, target)
	if move.sidestep != 0 {
		phase = fmt.Sprintf("sidestepping, progress %.3f/%.3f m", progress, target)
	} else if discoveryMoveSpeed(move) < 0 {
		phase = fmt.Sprintf("backing up, reverse progress %.3f/%.3f m", progress, target)
	}
	if move.turning {
		phase = fmt.Sprintf("turning, rotation %.3f/%.3f rad", progress, target)
		if move.turnStopping {
			phase = fmt.Sprintf("waiting for fresh stationary odometry after Stop, rotation %.3f/%.3f rad", progress, target)
		}
	}
	r.message = fmt.Sprintf("%s stopped: no progress for %.2f s exceeds 2.00 s (%s).", operation, stalled.Seconds(), phase)
	r.stopLocked()
	return true
}

// Finish the selected heading before translating. The initial departure
// footprint stays fixed across both phases and never follows the robot.
func (r *SiteRobot) stepDiscoveryTurnLocked(now time.Time) {
	move, pose := r.discoveryMove, r.observed.Pose
	progress := math.Remainder(pose.Yaw-move.startYaw, 2*math.Pi) * move.turnDirection
	angle := math.Abs(math.Remainder(move.yaw-move.startYaw, 2*math.Pi))
	drift := pose.Position.Distance(move.origin)
	// Abandon the leg at the original drift limit. Within the clearance
	// reserved for the turn, a confirmed stationary pose can be matched again.
	if drift > .06 {
		move.turnDrift = math.Max(move.turnDrift, drift)
		r.message = "Discovery turn drifted. Waiting for stationary odometry before replanning."
	}
	if drift > discoveryMargin || (move.turnDrift > 0 && progress < .025) || progress < -.08 || progress > angle+lookStopMargin {
		move.driftStop = drift > discoveryMargin && move.epoch == r.poseEpoch && progress >= 0 && progress <= angle
		var faults []string
		if move.turnDrift > 0 {
			faults = append(faults, fmt.Sprintf("turn position drift %.3f m exceeds 0.060 m", move.turnDrift))
		}
		if progress < -.08 {
			faults = append(faults, fmt.Sprintf("reverse rotation %.3f rad exceeds 0.080 rad", -progress))
		}
		if progress > angle+lookStopMargin {
			faults = append(faults, fmt.Sprintf("rotation overshoot %.3f rad exceeds %.3f rad", progress-angle, lookStopMargin))
		}
		r.message = fmt.Sprintf("Discovery stopped: %s (rotation %.3f/%.3f rad; odometry epoch %d).", strings.Join(faults, "; "), progress, angle, r.poseEpoch)
		r.stopLocked()
		return
	}
	remaining := math.Remainder(move.yaw-pose.Yaw, 2*math.Pi)
	// Stop on excessive overshoot even while waiting for the body to settle.
	if remaining*move.turnDirection < -discoveryHeadingTolerance {
		r.message = fmt.Sprintf("Discovery stopped: viewpoint turn overshot by %.3f rad (maximum 0.100 rad).", math.Abs(remaining))
		r.stopLocked()
		return
	}
	settled := move.turnStopping && move.settledAfterStop(pose)
	if r.stopForDiscoveryStallLocked(now, progress, angle, settled) {
		return
	}
	if move.turnStopping {
		if !settled {
			return
		}
		if move.turnDrift > 0 {
			if move.canReplanTurn {
				// Wait for the scan taken after the acknowledged Stop. The stall
				// and overall movement deadlines still apply during this wait.
				if !r.observed.CloudAt.After(move.turnStopAt) {
					return
				}
				if r.replanSettledTurnLocked(now, remaining) {
					return
				}
			}
			r.message = fmt.Sprintf("Discovery turn stopped after %.3f m position drift. Rechecking the viewpoint from the settled pose.", move.turnDrift)
			move.turnDrift = 0 // stationary evidence permits a new plan
			r.stopForReplanLocked()
			return
		}
		if math.Abs(remaining) <= discoveryHeadingTolerance {
			if err := r.startSettledDiscoveryLegLocked(now); err == nil {
				return
			} else if remaining*move.turnDirection <= .04 {
				r.message = err.Error()
				if errors.Is(err, errSettledClearance) {
					r.stopForReplanLocked()
				} else {
					r.stopLocked()
				}
				return
			}
			// The early stop left the original turn short and the path at
			// this heading is blocked. Finish turning toward the planned view.
		}
		// A conservative brake can stop short. Advance for one controller
		// tick at the supported rate, then Stop and measure again.
		move.turnStopping, move.turnPulse = false, true
		move.turnSampleAt = time.Time{}
	} else {
		age := math.Max(now.Sub(pose.Captured).Seconds(), now.Sub(pose.Received).Seconds())
		// Aim to stop at the near edge of the usable heading window.
		// Account for pose latency and travel until the next control tick.
		brake := discoveryHeadingTolerance + move.turnSpeed*(math.Max(0, age)+.1)
		if move.turnDrift > 0 || remaining*move.turnDirection <= brake || move.turnPulse {
			if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
				r.message = siteCommandFailure("Discovery turn stop", err)
				r.stopLocked()
				return
			}
			move.turnStopping, move.turnPulse, move.turnStopAt = true, false, now
			if acknowledgedAt := time.Now(); acknowledgedAt.After(move.turnStopAt) {
				move.turnStopAt = acknowledgedAt
			}
			move.turnSampleAt = time.Time{}
			return
		}
	}
	grid := r.searchGridLocked(r.departure, move.search)
	cells := sitenav.ClearanceCells{}
	if !grid.CheckTurnCells(pose.Position, pose.Yaw, move.yaw+move.turnDirection*turnClearanceAngle(move.turnSpeed), discoveryMargin, &cells) {
		if move.measurement != nil {
			move.measurement.Blocker = &cells
		}
		r.message = "Discovery stopped: blocked or unobserved floor in the viewpoint turn." + cells.HeightMessage()
		r.stopForReplanLocked()
		return
	}
	if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, 0, move.turnDirection*move.turnSpeed); err != nil {
		r.message = siteCommandFailure("Discovery turn", err)
		r.stopLocked()
	}
}

// Require two distinct captures after the acknowledged STOP with a stable
// position and yaw before replanning or starting the forward leg.
func (move *discoveryMove) settledAfterStop(pose sitenav.Pose) bool {
	if !pose.Captured.After(move.turnStopAt) || !pose.Received.After(move.turnStopAt) || !pose.Captured.After(move.turnSampleAt) {
		return false
	}
	if move.turnSampleAt.IsZero() || math.Abs(math.Remainder(pose.Yaw-move.turnSampleYaw, 2*math.Pi)) > .015 || pose.Position.Distance(move.turnSamplePosition) > .01 {
		move.turnSampleAt, move.turnSampleYaw, move.turnSamplePosition = pose.Captured, pose.Yaw, pose.Position
		return false
	}
	return pose.Captured.Sub(move.turnSampleAt) >= 100*time.Millisecond
}

// Revalidate the straight leg from the measured stationary pose. Only commit
// the new heading and endpoints once every constraint on the viewpoint holds.
func (r *SiteRobot) startSettledDiscoveryLegLocked(now time.Time) error {
	move, pose := r.discoveryMove, r.observed.Pose
	distance := move.origin.Distance(move.target)
	target := sitenav.Point{X: pose.Position.X + math.Cos(pose.Yaw)*distance, Y: pose.Position.Y + math.Sin(pose.Yaw)*distance}
	visited := r.discoveryHistory.visited
	if len(visited) == 0 || pose.Position.Distance(visited[0]) > 1.3 || target.Distance(visited[0]) > 1.3 {
		return errors.New("Discovery stopped: the settled turn would exceed the discovery radius.")
	}
	if r.discoveryHistory.blockedApproach.enters(pose.Position, target) {
		return errors.New("Discovery stopped: the settled heading returns to the blocked approach.")
	}
	for _, previous := range visited {
		if move.nextView == nil && target.Distance(previous) < .25 {
			return errors.New("Discovery stopped: the settled turn does not reach a separated viewpoint.")
		}
	}
	grid := r.searchGridLocked(r.departure, move.search)
	if err := discoveryClearanceError(grid, pose.Position, target, pose.Yaw); err != nil {
		return fmt.Errorf("%w: %w", errSettledClearance, err)
	}
	if move.checkArrival && !discoveryArrivalClear(grid, pose.Position, target, pose.Yaw, nil) {
		return fmt.Errorf("%w: insufficient stopping room near the waypoint", errSettledClearance)
	}
	move.origin, move.target, move.yaw = pose.Position, target, pose.Yaw
	if m := move.measurement; m != nil {
		m.observe(r)
		m.StopReason = "Settled at the viewpoint heading."
		move.measurement = nil
	}
	move.turning, move.turnStopping = false, false
	move.progress, move.progressAt = 0, now
	return nil
}
