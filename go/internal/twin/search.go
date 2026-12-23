package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const observingAfterStopMessage = "Stop was not acknowledged. Verify that Go2 has stopped with its controller. Position search is still matching fresh observations."

// Fresh observations may resolve an ambiguous final view, but an exhausted
// search must not spend the rest of its five-minute budget standing still.
const localizationFinalObservationWindow = 10 * time.Second
const localizationBlockedObservationWindow = 30 * time.Second

// Count new surfaces against the last meaningful gain. Small oscillations in
// the size of an accumulated scan do not extend a stationary search.
type localizationObservationWindow struct {
	deadline                    time.Time
	window                      time.Duration
	surfaces, views, directions int
	reason                      string
}

func supportedDirections(report twinrobot.SiteFusionReport) int {
	directions := 0
	for _, fit := range report.Tracking.Fits {
		if fit.Plausible || fit.Valid {
			directions = max(directions, fit.Directions)
		}
	}
	return directions
}

func (v *localizationObservationWindow) start(now time.Time, window time.Duration, reason string, report twinrobot.SiteFusionReport) {
	if !v.deadline.IsZero() {
		return
	}
	*v = localizationObservationWindow{deadline: now.Add(window), window: window, reason: reason,
		surfaces: report.Accepted, views: report.Tracking.IndependentViews, directions: supportedDirections(report)}
}

func (v *localizationObservationWindow) observe(now time.Time, report twinrobot.SiteFusionReport) {
	if v.deadline.IsZero() || !now.Before(v.deadline) || report.WaitingForObservations {
		return
	}
	directions := supportedDirections(report)
	if report.Accepted < v.surfaces+max(8, v.surfaces/10) && report.Tracking.IndependentViews <= v.views && directions <= v.directions {
		return
	}
	v.surfaces = max(v.surfaces, report.Accepted)
	v.views = max(v.views, report.Tracking.IndependentViews)
	v.directions = max(v.directions, directions)
	v.deadline = now.Add(v.window)
}

// The first settled pose is the starting view. Partial turns can add up to
// a new view, and turning back to an earlier one reuses its diagnostic record.
type searchViewpoints []sitenav.Pose

func nominalLookTarget(pose sitenav.Pose, side int) sitenav.Pose {
	pose.Yaw += float64(side) * 2 * math.Pi / twinrobot.LocalizationTurnCount
	return pose
}

// Prefer a new bearing only if the map predicts that it distinguishes the
// remaining positions better than the view we just matched.
func (v searchViewpoints) landmarkLook(pose sitenav.Pose, scores []float64) int {
	if len(scores) != 3 {
		return 0
	}
	// With two height bands and twelve adjacent ray pairs, this excludes a
	// gain smaller than half a metre of depth difference on one ray pair.
	const minGain = .5 / (2 * 12)
	best, direction := scores[0], 0
	for i, side := range [...]int{1, -1} {
		target := nominalLookTarget(pose, side)
		if scores[i+1]-scores[0] >= minGain && scores[i+1] > best && !slices.ContainsFunc(v, func(p sitenav.Pose) bool {
			return !sitenav.DistinctViewpoint(p, target)
		}) {
			best, direction = scores[i+1], side
		}
	}
	return direction
}

func (v *searchViewpoints) observe(pose sitenav.Pose) (index int, added bool) {
	for i, previous := range *v {
		if !sitenav.DistinctViewpoint(pose, previous) {
			return i, false
		}
	}
	*v = append(*v, pose)
	return len(*v) - 1, true
}

// A heading seen before a translation can reveal different geometry from here.
// Count bearings at this position, allowing for odometry and stopping tolerance.
func (v searchViewpoints) coversRotation(position sitenav.Point) bool {
	if len(v) < twinrobot.LocalizationTurnCount {
		return false
	}
	const maxGap = 2*math.Pi/twinrobot.LocalizationTurnCount + 5*math.Pi/180
	bearings := make([]float64, 0, len(v))
	for _, pose := range v {
		if pose.Position.Distance(position) < .20 {
			bearings = append(bearings, math.Remainder(pose.Yaw, 2*math.Pi))
		}
	}
	if len(bearings) < twinrobot.LocalizationTurnCount {
		return false
	}
	slices.Sort(bearings)
	previous := bearings[len(bearings)-1] - 2*math.Pi
	for _, yaw := range bearings {
		if yaw-previous > maxGap {
			return false
		}
		previous = yaw
	}
	return true
}

func (s *Server) startSearch(session *robotSession, q twinrobot.Request) error {
	var input twinrobot.SiteFusionRequest
	if err := json.Unmarshal(q.Fusion, &input); err != nil {
		return err
	}
	if err := twinrobot.ValidateSearchGeometry(input); err != nil {
		return err
	}
	room, err := s.Store.Frame(input.Frame)
	if err != nil {
		return err
	}
	if err := s.Store.SaveLocalizationGeometry(input); err != nil {
		return err
	}
	input.Reference = room.References[session.serial]
	ctx, cancel := context.WithTimeout(s.Context, 5*time.Minute)
	session.searchMu.Lock()
	if q.Sequence <= session.searchRoot {
		session.searchMu.Unlock()
		cancel()
		return errors.New("search superseded")
	}
	session.searchCancel = cancel
	session.searchFrames = input.Frames()
	session.searchRoot = q.Sequence
	session.searchState = "searching"
	session.searchMessage = "Checking robot observations"
	session.searchTurns, session.searchMoves = 0, 0
	session.searchPhase = "matching"
	session.searchReport = nil
	session.searchMu.Unlock()
	go s.runRoomSearch(ctx, cancel, session, q.Sequence, input, nil, false)
	return nil
}

func (s *Server) searchWithCamera(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest, camera func(context.Context, time.Time) (*sitenav.VisualHint, bool)) {
	s.runSearch(ctx, cancel, session, root, input, session.robot, camera)
}

func (s *Server) runRoomSearch(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest, camera func(context.Context, time.Time) (*sitenav.VisualHint, bool), stationary bool) {
	var motion twinrobot.SearchMotion
	if !stationary {
		motion = session.robot.NewDesktopSearchMotion(root)
	}
	s.runSearch(ctx, cancel, session, root, input, motion, camera)
}

func (s *Server) runSearch(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest, motion twinrobot.SearchMotion, camera func(context.Context, time.Time) (*sitenav.VisualHint, bool)) {
	stationary := motion == nil
	defer cancel()
	sequence := root
	recordSearch := func(state string, turn, moves int, reason string) {
		if s.capture != nil {
			s.capture.Event(session.serial, "localization", map[string]any{"root": root, "sequence": sequence, "state": state, "turn": turn, "moves": moves, "reason": reason})
		}
	}
	direction := 0
	settledAfter := time.Time{}
	var lastReport *twinrobot.SiteFusionReport
	lastReason := "No reliable position match"
	lastMatchIssue, blockedReason := "", ""
	blockedHeadings := map[int]bool{}
	details := func() string {
		parts := []string{lastReason}
		if lastMatchIssue != "" {
			parts = append(parts, lastMatchIssue)
		}
		if len(blockedHeadings) > 0 {
			heading := "headings"
			if len(blockedHeadings) == 1 {
				heading = "heading"
			}
			parts = append(parts, fmt.Sprintf("Nearby moves were blocked at %d %s. Latest rejection: %s.", len(blockedHeadings), heading, strings.TrimSuffix(blockedReason, ".")))
		}
		return strings.Join(parts, " ")
	}
	moves, turn := 0, 0
	finish := func(state, message string, report *twinrobot.SiteFusionReport) {
		recordSearch(state, turn, moves, message)
		session.searchMu.Lock()
		defer session.searchMu.Unlock()
		if session.searchRoot != root {
			return
		}
		session.searchState = state
		session.searchMessage = message
		if report != nil {
			session.searchReport, _ = json.Marshal(report)
		}
	}
	wait := func() bool {
		if owner, ok := session.robot.(interface{ Check() error }); ok && owner.Check() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
			return true
		}
	}
	fail := func(message string) {
		// Owner expiry can appear as a disconnected status before wait observes
		// the deadline. Keep the last matching and clearance diagnosis either way.
		if ctx.Err() != nil {
			message = "Position search ended. " + details()
		}
		log.Printf("localization stopped: %s", message)
		if !stationary {
			session.robot.Stop(root + 999999)
		}
		finish("failed", message, lastReport)
	}
	// A rescan during geometry preparation may finish before the session's
	// cancellation callback was registered. Check once before any search step.
	if s.Store != nil {
		for _, frame := range input.Frames() {
			if _, err := s.Store.Frame(frame); err != nil {
				finish("failed", err.Error(), nil)
				return
			}
		}
	}
	phase := func(value string) {
		session.searchMu.Lock()
		defer session.searchMu.Unlock()
		if session.searchRoot == root {
			session.searchPhase = value
		}
	}
	heading := 0
	var viewpoints searchViewpoints
	var preferredLookAttempts []sitenav.Point
	var landmarkTarget *sitenav.Pose
	observedTurns, observedMoves := -1, -1
	var epoch uint64
	var beforeLook time.Time
	var newLookHeadings int
	var lastLookStop string
	attempted := map[int]bool{}
	waitingForScan := false
	recoveringMotion := false
	var trySidestep bool
	var abortedMoveAt *sitenav.Pose
	var scanAfter int64
	awaitObservations := func(turn int, message string, retryMove bool) {
		nextPhase := "waiting"
		if input.PreviewOnly {
			nextPhase, message = "observing", observingAfterStopMessage
			if !session.robot.Status().StopUnconfirmed {
				message = "Go2 acknowledged Stop. Position search is matching fresh observations."
			}
		}
		waitingForScan = true
		scanAfter = session.robot.Status().ScanReceivedUnixNanos
		settledAfter = time.Now().Add(2 * time.Second)
		if retryMove {
			delete(attempted, turn)
		}
		recordSearch("waiting", turn, moves, message)
		log.Printf("localization waiting turn=%d moves=%d: %s", turn, moves, message)
		session.searchMu.Lock()
		defer session.searchMu.Unlock()
		if session.searchRoot == root {
			session.searchPhase = nextPhase
			session.searchMessage = message
		}
	}
	// Give partial turns time to accumulate, but stop trying once several
	// consecutive attempts have only revisited the same measured viewpoints.
	const stalledLookLimit = 5
	lastNewViewTurn := 0
	var finalView, blocked localizationObservationWindow
	// Keep one camera check for a later translation or a substantially different bearing.
	// Early views can all face the same wall, even if the search later sees a doorway.
	const maxCameraChecks = 4
	cameraChecksLeft := maxCameraChecks
	viewStarted := time.Now()
	newHeadingSinceCamera := false
	var lastCameraYaw float64
	translatedSinceCamera := false
	retriedBlockedView := false
	cameraCheckedHere := false
	blockedFailure := func() string {
		return fmt.Sprintf("No clear viewpoint became available. %s. Reposition Go2 on clear floor facing a mapped corner or doorway, then retry. %s", strings.TrimSuffix(blocked.reason, "."), details())
	}
	var lastSensorLog time.Time
	wallViewBlocked := false
	var nextStopRetry time.Time
	stopRetryDelay := time.Second
	waitingForOperator := false
	waitForOperator := func(turn int) {
		waitingForOperator = true
		lastReport, input.Visual = nil, nil
		cameraCheckedHere, recoveringMotion = false, false
		blocked, finalView = localizationObservationWindow{}, localizationObservationWindow{}
		awaitObservations(turn, "Waiting for the map connection and a fresh scan to continue searching.", true)
	}
searchLoop:
	for {
		var revision uint64
		var settledPose sitenav.Pose
		for {
			if !wait() {
				fail("Position search ended. " + details())
				return
			}
			state := session.robot.Status()
			if state.Disconnected {
				fail(state.Message)
				return
			}
			if !stationary && !input.PreviewOnly && !state.StopUnconfirmed && state.OperatorLeaseExpired {
				if !waitingForOperator {
					waitForOperator(turn)
				}
				continue
			}
			if waitingForOperator {
				waitingForOperator = false
				scanAfter = state.ScanReceivedUnixNanos
			}
			if state.StopUnconfirmed && !stationary && !input.PreviewOnly {
				// A failed Stop ends this search's authority to move. Discard
				// evidence from before the interruption and keep its deadline.
				nextStopRetry = time.Now().Add(stopRetryDelay)
				input.PreviewOnly, input.Explore, input.Visual = true, false, nil
				lastReport = nil
				recoveringMotion, cameraCheckedHere = false, false
				blocked, finalView = localizationObservationWindow{}, localizationObservationWindow{}
				viewStarted = time.Now()
				awaitObservations(turn, observingAfterStopMessage, false)
			}
			if state.StopUnconfirmed && input.PreviewOnly && !time.Now().Before(nextStopRetry) {
				if retry, ok := motion.(interface{ RetryUnconfirmedStop(uint64) }); ok {
					sequence++
					retry.RetryUnconfirmedStop(sequence)
					stopRetryDelay = min(2*stopRetryDelay, 8*time.Second)
					nextStopRetry = time.Now().Add(stopRetryDelay)
				}
			}
			if stationary && (state.Moving || !state.MeasurementsReady) {
				finish("failed", "Waiting for fresh stationary LiDAR and odometry.", nil)
				return
			}
			if !state.MeasurementsReady && time.Since(lastSensorLog) >= 5*time.Second {
				lastSensorLog = time.Now()
				lastMatchIssue = state.ReadinessMessage
				ages, _ := json.Marshal(map[string]*float64{"poseArrivalAgeMS": state.PoseReceivedAgeMS, "poseCaptureAgeMS": state.PoseCaptureAgeMS, "scanAgeMS": state.ScanAgeMS})
				log.Printf("localization waiting for measurements turn=%d arrivalTiming=%t ages=%s reason=%q", turn, state.UsingArrivalTiming, ages, state.ReadinessMessage)
			}
			if recoveringMotion && !state.MotionRecoveryAllowed {
				fail("Discovery cannot resume automatically after control or Stop confirmation was lost.")
				return
			}
			if !blocked.deadline.IsZero() && !time.Now().Before(blocked.deadline) {
				fail(blockedFailure())
				return
			}
			if !finalView.deadline.IsZero() && !time.Now().Before(finalView.deadline) {
				fail(finalView.reason + " " + details())
				return
			}
			if (state.MeasurementsReady || input.PreviewOnly && state.Pose) && !state.Moving && !time.Now().Before(settledAfter) &&
				(!waitingForScan || state.ScanReceivedUnixNanos > scanAfter) {
				settledPose = state.Odometry
				if len(viewpoints) > 0 && epoch != state.OdometryEpoch {
					fail("Position search stopped because Go2 odometry reset.")
					return
				}
				if !beforeLook.IsZero() && !settledPose.Captured.After(beforeLook) {
					continue
				}
				if (turn != observedTurns || moves != observedMoves) && !settledPose.Captured.IsZero() {
					observedTurns, observedMoves = turn, moves
					epoch = state.OdometryEpoch
					var added bool
					heading, added = viewpoints.observe(settledPose)
					if added {
						lastNewViewTurn = turn
						if !beforeLook.IsZero() {
							newHeadingSinceCamera = true
							newLookHeadings++
						}
					}
					if owner, ok := session.robot.(*ownedLocalizationRobot); ok {
						owner.diagnostics.selectHeading(heading)
					}
				}
				beforeLook = time.Time{}
				revision = state.ObservationRevision
				waitingForScan = false
				recoveringMotion = false
				break
			}
		}
		if ctx.Err() != nil {
			fail("Position search ended. " + details())
			return
		}
		if !input.PreviewOnly {
			phase("matching")
		}
		var report twinrobot.SiteFusionReport
		var err error
		// A new packet can clear a movement preflight without changing the wall
		// evidence. Recheck clearance below even when registration can be skipped.
		reuseGeometry := !input.PreviewOnly && (!blocked.deadline.IsZero() || cameraCheckedHere)
		if reuseGeometry && input.Visual == nil && lastReport != nil && !lastReport.VisualUsed &&
			!lastReport.WaitingForObservations && revision != 0 && revision == lastReport.ObservationRevision {
			report = *lastReport
		} else {
			sequence++
			report, err = session.robot.FuseLocalization(sequence, input)
		}
		if err == nil {
			blocked.observe(time.Now(), report)
			finalView.observe(time.Now(), report)
		}
		// Each verified camera pair belongs to one settled pose and fusion call.
		visual := input.Visual
		cameraCheckedHere = cameraCheckedHere || report.VisualUsed
		input.Visual = nil
		if err != nil {
			lastMatchIssue = err.Error()
			if errors.Is(err, context.DeadlineExceeded) {
				lastMatchIssue = "Matching the latest observations exceeded its time budget."
			}
		} else {
			lastMatchIssue = ""
			lastReport = &report
			if report.Message != "" {
				if !report.WaitingForObservations {
					lastReason = report.Message
				} else {
					lastMatchIssue = report.Message
				}
			}
		}
		recordSearch("matching", turn, moves, details())
		log.Printf("localization turn=%d candidates=%d accepted=%d rejected=%d reason=%q", turn, len(report.Candidates), report.Accepted, report.Rejected, details())
		session.searchMu.Lock()
		if session.searchRoot == root {
			if !input.PreviewOnly {
				session.searchMessage = details()
			}
			if lastReport != nil {
				session.searchReport, _ = json.Marshal(lastReport)
			}
		}
		session.searchMu.Unlock()
		// A single visible wall can yield a unique match with a table edge or
		// camera. In an exploring search, use the remaining measured-floor
		// viewpoints to seek a second wall. Only publish a fresh, settled fit.
		seekWall := err == nil && !stationary && input.Explore && report.HasUniqueFit() &&
			report.Tracking.Fits[report.Tracking.Selected].WallDirections == 1 && moves < 3 &&
			!wallViewBlocked && !attempted[turn] && abortedMoveAt == nil &&
			blocked.deadline.IsZero() && finalView.deadline.IsZero()
		if err == nil && len(report.Candidates) > 0 && !seekWall {
			report.RequestConfirmation = !input.PreviewOnly && report.HasUniqueFit()
			if input.GatewayConfirms {
				if input.PreviewOnly {
					finish("failed", "Go2 did not confirm Stop. Verify it has stopped with its controller before restarting discovery.", nil)
					return
				}
				if report.Frame == "" && len(input.Alternatives) == 0 {
					report.Frame = input.Frame
				}
				result := s.confirmSearchMatch(ctx, session.robot, session.serial, input, report, sequence)
				if result.State != "completed" {
					finish(result.State, result.Message, nil)
					return
				}
				report.ConfirmedFrame, report.RequestConfirmation = report.Frame, false
				report.Candidates = nil
				report.Message = result.Message
				finish("complete", result.Message, &report)
				return
			}
			session.pendingMu.Lock()
			// A reset or newer request can finish while matching is in flight.
			// Never publish a candidate from the discarded alignment afterward.
			if ctx.Err() != nil || sequence <= session.pendingSequence {
				session.pendingMu.Unlock()
				if ctx.Err() != nil {
					fail("Position search ended. " + details())
				}
				return
			}
			session.pending = report
			session.pendingFrame = input.Frame
			if report.Frame != "" {
				session.pendingFrame = report.Frame
			}
			session.pendingSequence = sequence
			session.pendingRoot = root
			session.pendingMu.Unlock()
			finish("complete", report.Message, &report)
			return
		}
		if stationary && (err != nil || report.WaitingForObservations || camera == nil || cameraCheckedHere) {
			if err != nil {
				finish("failed", err.Error(), nil)
			} else {
				finish("complete", report.Message, &report)
			}
			return
		}
		finalHeading := turn >= twinrobot.LocalizationTurnCount
		stalled := turn-lastNewViewTurn >= stalledLookLimit
		if input.Explore {
			finalHeading = stalled || viewpoints.coversRotation(settledPose.Position)
		}
		if !input.PreviewOnly && finalHeading && finalView.deadline.IsZero() {
			reason := "Position search exhausted its available viewpoints without confirming alignment."
			if !input.Explore && newLookHeadings < turn {
				reason = fmt.Sprintf("Position search reached its limit of %d turn attempts. Odometry confirmed %d new headings.", turn, newLookHeadings)
			}
			if input.Explore && stalled {
				reason = fmt.Sprintf("No new viewpoint in the last %d turn attempts. Odometry confirmed %d new headings during the search.", stalledLookLimit, newLookHeadings)
			}
			if newLookHeadings < turn && lastLookStop != "" {
				reason += " " + lastLookStop
			}
			window := localizationFinalObservationWindow
			if newLookHeadings < turn && input.Explore && moves < 3 {
				// The sweep has ended, but the robot can still reach a different view
				// if a fresh scan clears a previously blocked translation.
				window = localizationBlockedObservationWindow
			}
			blocked = localizationObservationWindow{}
			finalView.start(time.Now(), window, reason, report)
		}
		if report.WaitingForObservations {
			awaitObservations(turn, report.Message, false)
			continue
		}
		// Use LiDAR alone first at each new viewpoint. Only an unresolved match
		// warrants another camera pair. Never carry an old hint across motion.
		blockedRetry := !blocked.deadline.IsZero() && !retriedBlockedView
		newView := translatedSinceCamera || newHeadingSinceCamera
		plausibleView := newView && slices.ContainsFunc(report.Tracking.Fits, func(fit sitenav.RegistrationFit) bool { return fit.Plausible || fit.Valid })
		const laterCameraBearing = 115 * math.Pi / 180 // two nominal looks, with stopping tolerance
		yawSinceCamera := math.Abs(math.Remainder(settledPose.Yaw-lastCameraYaw, 2*math.Pi))
		// Even a weak single-wall fit leaves a direction along which camera
		// landmarks could distinguish positions. Sample widely separated views.
		parallelWallView := newView && yawSinceCamera >= laterCameraBearing && slices.ContainsFunc(report.Tracking.Fits, func(fit sitenav.RegistrationFit) bool {
			return fit.WallDirections == 1 && fit.Directions == 1
		})
		earlyRetry := cameraChecksLeft > 1 && (plausibleView || parallelWallView || blockedRetry)
		landmarkRetry := cameraChecksLeft > 0 && newView && landmarkTarget != nil && !sitenav.DistinctViewpoint(settledPose, *landmarkTarget)
		reservedRetry := cameraChecksLeft == 1 && plausibleView && (translatedSinceCamera || yawSinceCamera >= laterCameraBearing)
		// An unused camera check at the last distinct viewpoint can resolve
		// parallel walls even when LiDAR has no plausible fit of its own.
		finalCameraCheck := finalHeading && newView && cameraChecksLeft > 0
		if !seekWall && camera != nil && err == nil && !cameraCheckedHere && (input.PreviewOnly && cameraChecksLeft > 0 || cameraChecksLeft == maxCameraChecks || earlyRetry || reservedRetry || landmarkRetry || finalCameraCheck) {
			cameraChecksLeft--
			newHeadingSinceCamera = false
			lastCameraYaw = settledPose.Yaw
			translatedSinceCamera = false
			if blockedRetry {
				retriedBlockedView = true
			}
			deadline := time.Now().Add(25 * time.Second)
			if !blocked.deadline.IsZero() && blocked.deadline.Before(deadline) {
				deadline = blocked.deadline
			}
			attempt, end := context.WithDeadline(ctx, deadline)
			var canRetry bool
			input.Visual, canRetry = camera(attempt, viewStarted)
			cameraCheckedHere = true
			if !canRetry {
				camera = nil
			}
			end()
			if input.Visual != nil && !finalView.deadline.IsZero() {
				finalView.deadline = time.Now().Add(finalView.window)
			}
			// Both the scan and any shorter observation deadline can change while
			// waiting for camera frames. Recheck them even if verification failed.
			continue
		}
		if input.PreviewOnly {
			awaitObservations(turn, observingAfterStopMessage, false)
			continue
		}
		if !blocked.deadline.IsZero() && !time.Now().Before(blocked.deadline) {
			fail(blockedFailure())
			return
		}
		// Try one informative or corroborating look from each measured position
		// before walking.
		// Consume the choice on dispatch, including a clearance rejection, so
		// repeated scans or a partial turn cannot starve the ordinary search.
		lookPreference := 0
		corroborationSide, preferCorroboration := 0, false
		if input.Explore && err == nil && !finalHeading && blocked.deadline.IsZero() && finalView.deadline.IsZero() &&
			!slices.ContainsFunc(preferredLookAttempts, func(p sitenav.Point) bool { return settledPose.Position.Distance(p) < .20 }) {
			lookPreference = viewpoints.landmarkLook(settledPose, report.LookScores)
			if lookPreference == 0 {
				corroborationSide, preferCorroboration = viewpoints.corroborationLook(settledPose, report)
			}
		}
		// Translation and turn budgets are independent. Started translations
		// count even when aborted, because they may already have moved the robot.
		// Exhausting them must not discard the remaining permitted headings.
		// After a recoverable stop, check a fixed-heading sidestep on the
		// next settled scan. Ordinary moves wait for a distinct measured view
		// or a blocked sweep so they do not repeat the failed approach.
		if abortedMoveAt != nil && (finalHeading || sitenav.DistinctViewpoint(settledPose, *abortedMoveAt)) {
			abortedMoveAt = nil
		}
		var moveRejection error
		ordinaryStep := lookPreference == 0 && !preferCorroboration && !attempted[turn] && abortedMoveAt == nil
		if input.Explore && moves < 3 && (trySidestep || ordinaryStep) {
			attempted[turn] = true
			if ctx.Err() != nil {
				fail("Position search ended. " + details())
				return
			}
			sequence++
			step := motion.DiscoveryStep
			sideOnly := trySidestep
			if sideOnly {
				step = motion.RecoverySidestep
			}
			err := step(sequence, root)
			if errors.Is(err, twinrobot.ErrOperatorLease) {
				waitForOperator(turn)
				continue
			}
			trySidestep = sideOnly && errors.Is(err, twinrobot.ErrObservationUnavailable)
			if seekWall && (errors.Is(err, twinrobot.ErrObservationUnavailable) || errors.Is(err, twinrobot.ErrDiscoveryBlocked)) {
				// The rejected preflight consumed its order sequence. Match again
				// before offering the settled pose for confirmation.
				wallViewBlocked = true
				lastReport = nil
				input.Visual = visual
				cameraCheckedHere = false
				continue
			}
			if errors.Is(err, twinrobot.ErrObservationUnavailable) {
				awaitObservations(turn, err.Error(), true)
				continue
			}
			if errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				blockedHeadings[heading] = true
				blockedReason = err.Error()
				moveRejection = err
				log.Printf("discovery turn=%d move skipped: %v", turn, err)
			}
			if err != nil && !errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				if session.robot.Status().StopUnconfirmed {
					continue
				}
				fail(err.Error())
				return
			}
			if err == nil {
				moves++
				abortedMoveAt = nil
				landmarkTarget = nil
				blocked = localizationObservationWindow{}
				phase("advancing")
				session.searchMu.Lock()
				if session.searchRoot == root {
					session.searchMoves = moves
					session.searchMessage = "Moving to a nearby viewpoint"
					if sideOnly {
						session.searchMessage = "Sidestepping to a nearby viewpoint"
					} else if seekWall {
						session.searchMessage = "Moving for a view of another wall"
					}
				}
				session.searchMu.Unlock()
				for {
					if !wait() {
						fail("Position search ended. " + details())
						return
					}
					state := session.robot.Status()
					if state.StopUnconfirmed && !state.Disconnected {
						continue searchLoop
					}
					if state.Disconnected || state.DiscoveryState == 3 {
						message := searchMotionStopMessage(state)
						if !state.Disconnected && message == twinrobot.MovementLeaseLostMessage {
							waitForOperator(turn)
							continue searchLoop
						}
						if !state.Disconnected && state.MotionRecoveryAllowed {
							blockedHeadings[heading] = true
							blockedReason = message
							abortedMoveAt = &state.Odometry
							trySidestep = !sideOnly
							recoveringMotion = true
							cameraCheckedHere = false
							viewStarted = time.Now()
							awaitObservations(turn, message, false)
							continue searchLoop
						}
						if stoppedDriftViewEligible(state, settledPose, epoch, input) {
							lastReason = message // retain the guard even if cancellation wins the wait
							phase("observingStoppedView")
							sequence++
							final, err := matchStoppedDriftView(ctx, session, root, sequence, input, state, settledPose)
							if err == nil {
								lastReport = &final
								if final.HasUniqueFit() {
									finish("complete", final.Message, &final)
									return
								}
								message = final.Message
							} else {
								message += " Final stationary observation: " + err.Error()
								lastReport = &twinrobot.SiteFusionReport{Message: message}
							}
						}
						fail(message)
						return
					}
					if state.DiscoveryState == 2 && !state.Moving {
						// A translated position has different routes even at the same
						// heading. Match there, then consider walking again.
						if state.Odometry.Position.Distance(settledPose.Position) >= .20 && state.Odometry.Captured.After(settledPose.Captured) && state.OdometryEpoch == epoch {
							delete(attempted, turn)
						}
						finalView = localizationObservationWindow{} // assess the newly reached viewpoint
						translatedSinceCamera = true
						cameraCheckedHere = false
						break
					}
				}
				viewStarted = time.Now()
				settledAfter = viewStarted.Add(time.Second)
				phase("settling")
				continue // match the translated view before turning again
			}
		}
		if finalHeading {
			message := "Checking the final viewpoint for new localization evidence. " + details()
			if input.Explore && moves < 3 && blockedReason != "" {
				message = "Checking for new localization evidence and a clear path. " + details()
			}
			awaitObservations(turn, message, input.Explore && moves < 3)
			continue
		}
		if ctx.Err() != nil {
			fail("Position search ended. " + details())
			return
		}
		phase("turning")
		side := direction
		landmarkTarget = nil
		if lookPreference != 0 {
			side = lookPreference
		} else if preferCorroboration {
			side = corroborationSide
		}
		if lookPreference != 0 || preferCorroboration {
			preferredLookAttempts = append(preferredLookAttempts, settledPose.Position)
		}
		sequence++
		err = motion.Look(sequence, side)
		if errors.Is(err, twinrobot.ErrOperatorLease) {
			waitForOperator(turn)
			continue
		}
		if owner, ok := session.robot.(*ownedLocalizationRobot); ok && lookPreference != 0 && !seekWall {
			owner.diagnostics.recordLandmarkLook(report, side, err)
		}
		if err != nil {
			if seekWall && (errors.Is(err, twinrobot.ErrObservationUnavailable) || errors.Is(err, twinrobot.ErrDiscoveryBlocked)) {
				// Try the ordinary translation from this stance if the preferred
				// look could not start. A fresh match owns the next sequence.
				lastReport = nil
				input.Visual = visual
				cameraCheckedHere = false
				continue
			}
			if errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				if moveRejection != nil {
					err = fmt.Errorf("%w. %s", moveRejection, strings.TrimPrefix(err.Error(), twinrobot.ErrDiscoveryBlocked.Error()+": "))
				}
				if side == 0 { // Neither side has room for a look.
					abortedMoveAt = nil
				}
				direction = 0 // Re-evaluate both sides on the next fresh scan.
			}
			if errors.Is(err, twinrobot.ErrDiscoveryBlocked) || blockedHeadings[heading] && errors.Is(err, twinrobot.ErrObservationUnavailable) {
				blocked.start(time.Now(), localizationBlockedObservationWindow, err.Error(), report)
			}
			if errors.Is(err, twinrobot.ErrObservationUnavailable) || errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				awaitObservations(turn, err.Error(), input.Explore)
				continue
			}
			if session.robot.Status().StopUnconfirmed {
				continue
			}
			fail(err.Error())
			return
		}
		session.searchMu.Lock()
		if session.searchRoot == root {
			session.searchTurns = turn + 1
			session.searchMessage = "Turning and matching on Linux"
			if seekWall {
				session.searchMessage = "Turning for a view of another mapped wall"
			} else if lookPreference != 0 {
				session.searchMessage = "Turning to compare mapped surfaces that distinguish the possible positions"
			} else if preferCorroboration {
				session.searchMessage = "Turning to gather independent localization evidence"
			}
		}
		session.searchMu.Unlock()
		if lookPreference != 0 {
			target := nominalLookTarget(settledPose, side)
			landmarkTarget = &target
		}
		turn++
		beforeLook = settledPose.Captured
		blocked = localizationObservationWindow{}
		for {
			if !wait() {
				fail("Position search ended. " + details())
				return
			}
			state := session.robot.Status()
			if state.StopUnconfirmed && !state.Disconnected {
				continue searchLoop
			}
			if state.LookState == 3 || state.Disconnected {
				message := searchMotionStopMessage(state)
				if !state.Disconnected && message == twinrobot.MovementLeaseLostMessage {
					waitForOperator(turn)
					continue searchLoop
				}
				if !state.Disconnected && state.MotionRecoveryAllowed {
					if state.Odometry.Captured.After(beforeLook) {
						beforeLook = state.Odometry.Captured
					}
					direction = 0
					lastLookStop = message
					trySidestep = true
					blocked.start(time.Now(), localizationBlockedObservationWindow, message, report)
					recoveringMotion = true
					cameraCheckedHere = false
					viewStarted = time.Now()
					awaitObservations(turn, message, true)
					continue searchLoop
				}
				if stoppedDriftViewEligible(state, settledPose, epoch, input) {
					lastReason = message
					phase("observingStoppedView")
					sequence++
					final, err := matchStoppedDriftView(ctx, session, root, sequence, input, state, settledPose)
					if err == nil {
						lastReport = &final
						if final.HasUniqueFit() {
							finish("complete", final.Message, &final)
							return
						}
						message = final.Message
					} else {
						message += " Final stationary observation: " + err.Error()
						lastReport = &twinrobot.SiteFusionReport{Message: message}
					}
				}
				fail(message)
				return
			}
			if state.LookState == 2 && !state.Moving {
				if state.Odometry.Captured.After(beforeLook) {
					beforeLook = state.Odometry.Captured
				}
				cameraCheckedHere = false
				if direction == 0 && (state.LookDirection == 1 || state.LookDirection == -1) {
					direction = state.LookDirection
				}
				viewStarted = time.Now()
				settledAfter = viewStarted.Add(time.Second)
				break
			}
		}
	}
}

// Packet rejection diagnostics may update the legacy message after a movement
// has stopped. Its latched failure records why this goal stopped; a terminal
// stream disconnection still takes precedence over that historical motion.
func searchMotionStopMessage(state twinrobot.SiteRobotSnapshot) string {
	if !state.Disconnected && state.LastMotionFailure != "" {
		return state.LastMotionFailure
	}
	return state.Message
}

func (s *Server) confirmSearchMatch(ctx context.Context, robot robotControl, serial string, input twinrobot.SiteFusionRequest, report twinrobot.SiteFusionReport, match uint64) twinrobot.CommandResult {
	result := func(state, message string) twinrobot.CommandResult {
		return twinrobot.CommandResult{State: state, Message: message}
	}
	frame := report.Frame
	if !report.HasUniqueFit() || !input.ContainsFrame(frame) {
		return result("rejected", "The search did not produce one reliable position. No alignment was confirmed.")
	}
	err := s.Store.withFrame(frame, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if owner, ok := robot.(interface{ Check() error }); ok {
			if err := owner.Check(); err != nil {
				return err
			}
		}
		return robot.ConfirmLocalization(match+1, match, frame, 0)
	})
	if err != nil {
		if ctx.Err() != nil {
			return result("canceled", ctx.Err().Error())
		}
		if errors.Is(err, twinrobot.ErrLocalizationSearchSuperseded) {
			return result("superseded", err.Error())
		}
		return result("rejected", "The candidate could not be confirmed: "+err.Error())
	}
	snapshot := robot.Status()
	if !snapshot.Aligned || snapshot.Frame != frame {
		return result("failed", "The controller did not confirm the selected room alignment.")
	}
	message := "Go2's position was confirmed."
	if len(input.Alternatives) > 0 {
		message = fmt.Sprintf("I found my position in room %s after checking %d saved maps.", strings.SplitN(frame, "/", 2)[0], len(input.Alternatives)+1)
	}
	if err := s.Store.SaveReferences(frame, serial, report.Reference); err != nil {
		message += " The alignment is active, but its reference observations could not be saved: " + err.Error()
	}
	return result("completed", message)
}
