package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Fresh observations may resolve an ambiguous final view, but an exhausted
// search must not spend the rest of its five-minute budget standing still.
const localizationFinalObservationWindow = 10 * time.Second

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
	session.searchRoot = q.Sequence
	session.searchState = "searching"
	session.searchMessage = "Checking robot observations"
	session.searchTurns, session.searchMoves = 0, 0
	session.searchPhase = "matching"
	session.searchReport = nil
	session.searchMu.Unlock()
	go s.search(ctx, cancel, session, q.Sequence, input)
	return nil
}
func (s *Server) search(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest) {
	s.searchWithCamera(ctx, cancel, session, root, input, nil)
}

func (s *Server) searchWithCamera(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest, camera func(context.Context, time.Time) *sitenav.VisualHint) {
	defer cancel()
	sequence := root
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
			parts = append(parts, fmt.Sprintf("Nearby moves were blocked at %d %s: %s.", len(blockedHeadings), heading, strings.TrimSuffix(blockedReason, ".")))
		}
		return strings.Join(parts, " ")
	}
	finish := func(state, message string, report *twinrobot.SiteFusionReport) {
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
		session.robot.Stop(root + 999999)
		finish("failed", message, lastReport)
	}
	phase := func(value string) {
		session.searchMu.Lock()
		defer session.searchMu.Unlock()
		if session.searchRoot == root {
			session.searchPhase = value
		}
	}
	moves := 0
	attempted := map[int]bool{}
	waitingForScan := false
	recoveringMotion := false
	var scanAfter int64
	awaitObservations := func(turn int, message string, retryMove bool) {
		waitingForScan = true
		scanAfter = session.robot.Status().ScanReceivedUnixNanos
		settledAfter = time.Now().Add(2 * time.Second)
		if retryMove {
			delete(attempted, turn)
		}
		log.Printf("localization waiting turn=%d moves=%d: %s", turn, moves, message)
		session.searchMu.Lock()
		defer session.searchMu.Unlock()
		if session.searchRoot == root {
			session.searchPhase = "waiting"
			session.searchMessage = message
		}
	}
	maxTurns := twinrobot.LocalizationTurnCount
	if input.Explore {
		// Inspect each heading at most once; returning to the initial heading
		// adds no new viewpoint when all translations were blocked.
		maxTurns--
	}
	var finalObservationDeadline time.Time
	cameraAttempts, lastCameraView := 0, -1
	viewStarted := time.Now()
searchLoop:
	for turn := 0; turn <= maxTurns; {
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
			if recoveringMotion && !state.MotionRecoveryAllowed {
				fail("Discovery cannot resume automatically after control or Stop confirmation was lost.")
				return
			}
			if !finalObservationDeadline.IsZero() && !time.Now().Before(finalObservationDeadline) {
				fail("Position search exhausted its available viewpoints without confirming alignment. " + details())
				return
			}
			if state.MeasurementsReady && !state.Moving && !time.Now().Before(settledAfter) &&
				(!waitingForScan || state.ScanReceivedUnixNanos > scanAfter) {
				waitingForScan = false
				recoveringMotion = false
				break
			}
		}
		if ctx.Err() != nil {
			fail("Position search ended. " + details())
			return
		}
		phase("matching")
		sequence++
		report, err := session.robot.FuseLocalization(sequence, input)
		// The initial camera hint is checked against fresh paired odometry by
		// FuseLocalization. Never reuse that captured view after a search turn.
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
				lastReason = report.Message
			}
		}
		log.Printf("localization turn=%d candidates=%d accepted=%d rejected=%d reason=%q", turn, len(report.Candidates), report.Accepted, report.Rejected, details())
		session.searchMu.Lock()
		if session.searchRoot == root {
			session.searchMessage = details()
			if lastReport != nil {
				session.searchReport, _ = json.Marshal(lastReport)
			}
		}
		session.searchMu.Unlock()
		if err == nil && len(report.Candidates) > 0 {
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
			session.pendingSequence = sequence
			session.pendingRoot = root
			session.pendingMu.Unlock()
			finish("complete", report.Message, &report)
			return
		}
		if turn == maxTurns && finalObservationDeadline.IsZero() {
			finalObservationDeadline = time.Now().Add(localizationFinalObservationWindow)
		}
		if report.WaitingForObservations {
			awaitObservations(turn, report.Message, false)
			continue
		}
		// A successful registration or missing observations must never start vision.
		// Each attempt is tied to this settled viewpoint and the parent search.
		if camera != nil && err == nil && cameraAttempts < 4 && lastCameraView != turn+moves {
			lastCameraView = turn + moves
			cameraAttempts++
			attempt, end := context.WithTimeout(ctx, 25*time.Second)
			input.Visual = camera(attempt, viewStarted)
			end()
			if input.Visual != nil && turn == maxTurns {
				finalObservationDeadline = time.Now().Add(localizationFinalObservationWindow)
			}
			continue // recheck readiness and ownership before fusion or movement
		}
		// Translation and turn budgets are independent. Started translations
		// count even when aborted, because they may already have moved the robot.
		// Exhausting them must not discard the remaining permitted headings.
		if input.Explore && moves < 3 && !attempted[turn] {
			attempted[turn] = true
			if ctx.Err() != nil {
				fail("Position search ended. " + details())
				return
			}
			sequence++
			err := session.robot.DiscoveryStep(sequence, root)
			if errors.Is(err, twinrobot.ErrObservationUnavailable) {
				awaitObservations(turn, err.Error(), true)
				continue
			}
			if errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				blockedHeadings[turn] = true
				blockedReason = err.Error()
				log.Printf("discovery turn=%d move skipped: %v", turn, err)
			}
			if err != nil && !errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				fail(err.Error())
				return
			}
			if err == nil {
				moves++
				phase("advancing")
				session.searchMu.Lock()
				if session.searchRoot == root {
					session.searchMoves = moves
					session.searchMessage = "Moving to a nearby viewpoint on observed floor"
				}
				session.searchMu.Unlock()
				for {
					if !wait() {
						fail("Position search ended. " + details())
						return
					}
					state := session.robot.Status()
					if state.Disconnected || state.DiscoveryState == 3 {
						message := searchMotionStopMessage(state)
						if !state.Disconnected && state.MotionRecoveryAllowed {
							blockedHeadings[turn] = true
							blockedReason = message
							recoveringMotion = true
							viewStarted = time.Now()
							awaitObservations(turn, message, true)
							continue searchLoop
						}
						fail(message)
						return
					}
					if state.DiscoveryState == 2 && !state.Moving {
						break
					}
				}
				viewStarted = time.Now()
				settledAfter = viewStarted.Add(time.Second)
				phase("settling")
				continue // match the translated view before turning again
			}
		}
		if turn == maxTurns {
			message := "Final observation check, at most 10 seconds. " + details()
			if input.Explore && moves < 3 && blockedReason != "" {
				message = "Final clear-floor check, at most 10 seconds. " + details()
			}
			awaitObservations(turn, message, input.Explore && moves < 3)
			continue
		}
		if ctx.Err() != nil {
			fail("Position search ended. " + details())
			return
		}
		phase("turning")
		sequence++
		if err = session.robot.Look(sequence, direction); err != nil {
			if errors.Is(err, twinrobot.ErrObservationUnavailable) || errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				awaitObservations(turn, err.Error(), input.Explore)
				continue
			}
			fail(err.Error())
			return
		}
		session.searchMu.Lock()
		if session.searchRoot == root {
			session.searchTurns = turn + 1
			session.searchMessage = "Turning and matching on Linux"
		}
		session.searchMu.Unlock()
		turn++
		for {
			if !wait() {
				fail("Position search ended. " + details())
				return
			}
			state := session.robot.Status()
			if state.LookState == 3 || state.Disconnected {
				message := searchMotionStopMessage(state)
				if !state.Disconnected && state.MotionRecoveryAllowed {
					recoveringMotion = true
					viewStarted = time.Now()
					awaitObservations(turn, message, true)
					continue searchLoop
				}
				fail(message)
				return
			}
			if state.LookState == 2 && !state.Moving {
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
