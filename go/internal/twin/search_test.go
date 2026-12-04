package twin

import (
	"context"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func (s *Server) search(ctx context.Context, cancel context.CancelFunc, session *robotSession, root uint64, input twinrobot.SiteFusionRequest) {
	s.searchWithCamera(ctx, cancel, session, root, input, nil)
}

type searchRobot struct {
	*twinrobot.SiteRobot
	ready                                          bool
	turns, matchAfter                              int
	reject                                         bool
	stopped                                        uint64
	directions                                     []int
	visuals                                        []*sitenav.VisualHint
	moves, discoveryAttempts                       int
	discoveryBlocked, discoveryFailed, matchOnMove bool
	discoveryAllowedTurns                          map[int]bool
	fusionTimeoutAfter                             int
	statusHook                                     func(twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot
	fusionHook                                     func() (twinrobot.SiteFusionReport, error)
	discoveryHook                                  func(int) error
	matchTimes, discoveryTimes                     []time.Time
}

func (r *searchRobot) NewDesktopSearchMotion(uint64) twinrobot.SearchMotion { return r }

type desktopMotionTestRobot struct {
	*searchRobot
	motion *searchRobot
	root   uint64
}

func (r *desktopMotionTestRobot) NewDesktopSearchMotion(root uint64) twinrobot.SearchMotion {
	r.root = root
	return r.motion
}

func TestDesktopRoomSearchDispatchesThroughSearchMotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &desktopMotionTestRobot{searchRobot: &searchRobot{ready: true, matchAfter: -1}, motion: &searchRobot{discoveryBlocked: true}}
		robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			report := twinrobot.SiteFusionReport{}
			if robot.motion.turns == 1 {
				report.Candidates = []twinrobot.SiteRobotCandidate{{X: 1}}
			}
			return report, nil
		}
		const root = 1000000
		session := &robotSession{robot: robot, searchRoot: root}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		(&Server{}).runRoomSearch(ctx, cancel, session, root, twinrobot.SiteFusionRequest{Explore: true}, nil, false)
		if robot.root != root || robot.motion.discoveryAttempts != 1 || robot.motion.turns != 1 || robot.turns != 0 || robot.discoveryAttempts != 0 || session.searchState != "complete" {
			t.Fatalf("desktop search root=%d, steps=%d, turns=%d: %s", robot.root, robot.motion.discoveryAttempts, robot.motion.turns, session.searchMessage)
		}
	})
}

func (r *searchRobot) Status() twinrobot.SiteRobotSnapshot {
	state := twinrobot.SiteRobotSnapshot{Odometry: sitenav.Pose{Captured: time.Now(), Yaw: -float64(r.turns) * math.Pi / 3}, MeasurementsReady: r.ready, ScanReady: r.ready, ScanReceivedUnixNanos: time.Now().UnixNano(), LookState: 2, LookDirection: -1, DiscoveryState: func() int {
		if r.discoveryFailed {
			return 3
		}
		return 2
	}()}
	if r.statusHook != nil {
		return r.statusHook(state)
	}
	return state
}
func (r *searchRobot) FuseLocalization(sequence uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	r.visuals = append(r.visuals, input.Visual)
	r.matchTimes = append(r.matchTimes, time.Now())
	if r.fusionHook != nil {
		return r.fusionHook()
	}
	if r.fusionTimeoutAfter > 0 && len(r.visuals) > r.fusionTimeoutAfter {
		return twinrobot.SiteFusionReport{}, context.DeadlineExceeded
	}
	if r.matchOnMove && r.moves > 0 || !r.matchOnMove && r.matchAfter >= 0 && r.turns >= r.matchAfter {
		return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
	}
	return twinrobot.SiteFusionReport{Message: "Several room positions still fit.", Accepted: 42}, nil
}
func (r *searchRobot) Look(sequence uint64, direction int) error {
	r.directions = append(r.directions, direction)
	r.turns++
	if r.reject {
		return errors.New("obstacle blocks turn")
	}
	return nil
}
func (r *searchRobot) Stop(sequence uint64) { r.stopped = sequence }
func TestLinuxSearchOwnsTurnsAndCandidateSequence(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: 2}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Frame: "room/frame"})
	if robot.turns != 2 || session.searchState != "complete" || session.pendingSequence != 1000005 || session.pendingRoot != 1000000 {
		t.Fatalf("turns=%d state=%s sequence=%d", robot.turns, session.searchState, session.pendingSequence)
	}
	if len(robot.directions) != 2 || robot.directions[0] != 0 || robot.directions[1] != -1 {
		t.Fatalf("lost turn direction: %v", robot.directions)
	}
	if robot.stopped != 0 {
		t.Fatal("successful preview stopped with a superseding order")
	}
}
func TestLinuxSearchRejectsUnsafeTurnAndNeverRetries(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: -1, reject: true}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{})
	if robot.turns != 1 || robot.stopped != 1999999 || session.searchState != "failed" || session.searchMessage != "obstacle blocks turn" {
		t.Fatalf("unexpected search: %+v", session)
	}
}
func TestLinuxSearchWaitsForMeasurementsAndCancels(t *testing.T) {
	robot := &searchRobot{ready: false}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{})
	if robot.turns != 0 || robot.stopped != 1999999 || session.searchState != "failed" {
		t.Fatalf("unexpected search: %+v", session)
	}
}
func TestLinuxSearchHasBoundedFullRotation(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: -1}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{})
	if robot.moves != 0 || robot.discoveryAttempts != 0 || robot.turns != 6 || session.searchState != "failed" || !strings.Contains(session.searchMessage, "Several room positions") || !strings.Contains(string(session.searchReport), `"Accepted":42`) {
		t.Fatalf("unbounded search: %d %s", robot.turns, session.searchState)
	}
}

func TestLinuxSearchUsesCameraHintOnlyBeforeTheFirstTurn(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: 1}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hint := &sitenav.VisualHint{Position: sitenav.Point{X: 2, Y: 3}, Inliers: 80, Residual: 1}
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Frame: "room/frame", Visual: hint})
	if session.searchState != "complete" || robot.turns != 1 || len(robot.visuals) != 2 {
		t.Fatalf("search did not match after one turn: state=%s turns=%d matches=%d", session.searchState, robot.turns, len(robot.visuals))
	}
	if robot.visuals[0] != hint || robot.visuals[1] != nil {
		t.Fatalf("camera hint missing initially or reused after turning: %v", robot.visuals)
	}
}

func (r *searchRobot) RecoverySidestep(sequence, root uint64) error {
	return twinrobot.ErrDiscoveryBlocked
}

func (r *searchRobot) DiscoveryStep(sequence, root uint64) error {
	r.discoveryAttempts++
	r.discoveryTimes = append(r.discoveryTimes, time.Now())
	if r.discoveryHook != nil {
		if err := r.discoveryHook(r.discoveryAttempts); err != nil {
			return err
		}
	}
	if r.discoveryBlocked || r.discoveryAllowedTurns != nil && !r.discoveryAllowedTurns[r.turns] {
		return fmt.Errorf("%w: floor ahead is unobserved", twinrobot.ErrDiscoveryBlocked)
	}
	r.moves++
	return nil
}

func TestDiscoverySearchMatchesTranslatedViewBeforeAnotherTurn(t *testing.T) {
	robot := &searchRobot{ready: true, matchOnMove: true}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.turns != 0 || robot.moves != 1 || session.searchMoves != 1 {
		t.Fatalf("did not gather a translated view: state=%s turns=%d moves=%d", session.searchState, robot.turns, robot.moves)
	}
	if len(robot.visuals) != 2 {
		t.Fatalf("did not re-match immediately after moving: %d", len(robot.visuals))
	}
}

func TestDiscoverySearchWalksAgainFromMeasuredNewPosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchAfter: -1}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			state.Odometry.Position.X = .4 * float64(robot.moves)
			return state
		}
		robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if robot.moves == 2 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{Message: "Two room positions still fit."}, nil
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || robot.moves != 2 || robot.turns != 0 || len(robot.matchTimes) != 3 {
			t.Fatalf("state=%s moves=%d looks=%d matches=%d", session.searchState, robot.moves, robot.turns, len(robot.matchTimes))
		}
	})
}

func TestDiscoverySearchIsBoundedAndBlockedViewpointsAreSkipped(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			t.Parallel()
			robot := &searchRobot{ready: true, matchAfter: -1, discoveryBlocked: blocked}
			if blocked {
				robot.fusionTimeoutAfter = 1
			}
			session := &robotSession{robot: robot, searchRoot: 1000000}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			// Observe the bounded stationary phase, then exercise cancellation.
			// The production search allows only a short final observation window.
			robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
				if session.searchPhase == "waiting" {
					cancel()
				}
				return state
			}
			(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
			wantTurns, wantMoves, wantAttempts := 5, 3, 3
			if blocked {
				wantTurns, wantMoves, wantAttempts = 5, 0, 6
				for _, reason := range []string{"Several room positions still fit", "exceeded its time budget", "blocked at 6 headings", "floor ahead is unobserved"} {
					if !strings.Contains(session.searchMessage, reason) {
						t.Errorf("lost %q in %q", reason, session.searchMessage)
					}
				}
				if !strings.Contains(string(session.searchReport), `"Accepted":42`) {
					t.Error("timeout discarded the last matching evidence")
				}
			}
			if session.searchState != "failed" || robot.turns != wantTurns || robot.discoveryAttempts != wantAttempts || robot.moves != wantMoves || robot.stopped == 0 {
				t.Fatalf("unbounded search: state=%s turns=%d moves=%d attempts=%d", session.searchState, robot.turns, robot.moves, robot.discoveryAttempts)
			}
			if len(robot.visuals) != robot.turns+robot.moves+1 {
				t.Fatal("matched the same viewpoint repeatedly")
			}
		})
	}
}

func TestDiscoveryMovementFailureEndsSearch(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: -1, discoveryFailed: true}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "failed" || robot.turns != 0 || robot.moves != 1 || robot.stopped == 0 {
		t.Fatal("failed movement continued discovery")
	}
}

func TestDiscoverySearchFindsAnOpeningAtTheNextHeading(t *testing.T) {
	robot := &searchRobot{ready: true, matchOnMove: true, discoveryAllowedTurns: map[int]bool{1: true}}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.turns != 1 || robot.moves != 1 || robot.discoveryAttempts != 2 || len(robot.visuals) != 3 {
		t.Fatalf("missed the clear 60-degree viewpoint: state=%s turns=%d moves=%d attempts=%d matches=%d", session.searchState, robot.turns, robot.moves, robot.discoveryAttempts, len(robot.visuals))
	}
}

func TestDiscoverySearchAlreadyMatchedDoesNotMove(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: 0}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.turns != 0 || robot.moves != 0 || robot.discoveryAttempts != 0 || len(robot.visuals) != 1 {
		t.Fatal("moved despite sufficient initial observations")
	}
}

func TestSearchCannotPublishCandidateAfterLocalizationReset(t *testing.T) {
	robot := &searchRobot{ready: true, matchAfter: 0}
	session := &robotSession{robot: robot, searchRoot: 2000000, pendingSequence: 2000000, pendingRoot: 2000000}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if len(session.pending.Candidates) != 0 || session.pendingSequence != 2000000 || session.searchState == "complete" {
		t.Fatal("superseded search restored a discarded position")
	}
	if robot.turns != 0 || robot.moves != 0 {
		t.Fatal("superseded search moved the robot")
	}
}

func TestDiscoveryRecoversPreflightSensorsOnlyAfterNewScanAndDelay(t *testing.T) {
	t.Parallel()
	robot := &searchRobot{ready: true, matchOnMove: true}
	robot.discoveryHook = func(attempt int) error {
		if attempt == 1 {
			return fmt.Errorf("%w: waiting for floor", twinrobot.ErrObservationUnavailable)
		}
		return nil
	}
	robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
		// A new receipt is useful even when the geometric fingerprint is unchanged.
		state.ObservationRevision = 42
		state.ScanReceivedUnixNanos = 10
		if len(robot.discoveryTimes) > 0 && time.Since(robot.discoveryTimes[0]) >= 2200*time.Millisecond {
			state.ScanReceivedUnixNanos = 11
		}
		return state
	}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.turns != 0 || robot.moves != 1 || robot.discoveryAttempts != 2 || len(robot.visuals) != 3 {
		t.Fatalf("sensor recovery failed: state=%s turns=%d moves=%d attempts=%d matches=%d", session.searchState, robot.turns, robot.moves, robot.discoveryAttempts, len(robot.visuals))
	}
	if robot.matchTimes[1].Sub(robot.discoveryTimes[0]) < 2200*time.Millisecond {
		t.Fatal("re-matched before both the new scan and recovery delay")
	}
}

func TestDiscoveryDoesNotRetryStaleScanAndStopCancelsWait(t *testing.T) {
	t.Parallel()
	robot := &searchRobot{ready: true, matchAfter: -1}
	robot.discoveryHook = func(int) error { return twinrobot.ErrObservationUnavailable }
	var revision uint64
	robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
		state.ScanReceivedUnixNanos = 10
		revision++
		state.ObservationRevision = revision // Fingerprint changes alone are not fresh receipts.
		return state
	}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 2700*time.Millisecond)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "failed" || robot.stopped != 1999999 || robot.discoveryAttempts != 1 || len(robot.visuals) != 1 || robot.turns != 0 || robot.moves != 0 {
		t.Fatalf("stale scan restarted work or cancellation missed STOP: state=%s attempts=%d matches=%d turns=%d moves=%d stop=%d", session.searchState, robot.discoveryAttempts, len(robot.visuals), robot.turns, robot.moves, robot.stopped)
	}
}

func TestDiscoveryCannotRecoverAfterControlLostDuringWait(t *testing.T) {
	t.Parallel()
	robot := &searchRobot{ready: true, matchAfter: -1}
	var abortedAt time.Time
	robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
		if robot.moves == 1 {
			if abortedAt.IsZero() {
				abortedAt = time.Now()
			}
			state.DiscoveryState = 3
			state.MotionRecoveryAllowed = time.Since(abortedAt) < 250*time.Millisecond
			state.Message = "Stopped for changed floor observations"
		}
		return state
	}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "failed" || !strings.Contains(session.searchMessage, "cannot resume automatically") || robot.stopped != 1999999 || robot.turns != 0 || robot.moves != 1 || robot.discoveryAttempts != 1 || len(robot.visuals) != 1 {
		t.Fatalf("control loss was cleared by a retry: state=%s message=%q moves=%d attempts=%d matches=%d", session.searchState, session.searchMessage, robot.moves, robot.discoveryAttempts, len(robot.visuals))
	}
}

func TestDiscoveryRetriesAbortedMovesFromDifferentViews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchAfter: -1}
		var moveTurns []int
		robot.discoveryHook = func(int) error {
			moveTurns = append(moveTurns, robot.turns)
			return nil
		}
		var abortedAt time.Time
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			// Small look turns must add up to a distinct view before retrying.
			state.Odometry.Yaw = float64(robot.turns) * 5 * math.Pi / 180
			if robot.moves > 0 && robot.moves < 3 {
				if abortedAt.IsZero() {
					abortedAt = time.Now()
				}
				state.DiscoveryState = 3
				state.MotionRecoveryAllowed = true
				state.Message = "Discovery stopped: floor observations changed."
			}
			return state
		}
		robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if robot.moves == 3 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{Message: "Need a new viewpoint"}, nil
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || !slices.Equal(moveTurns, []int{0, 3, 6}) || robot.stopped != 0 {
			t.Fatalf("state=%s move starts after look turns %v stop=%d", session.searchState, moveTurns, robot.stopped)
		}
		if robot.matchTimes[1].Sub(abortedAt) < 2*time.Second {
			t.Fatal("motion recovery skipped the settle delay")
		}
	})
}

type searchRobotWithoutTurnClearance struct{ *searchRobot }

func (r *searchRobotWithoutTurnClearance) Look(_ uint64, direction int) error {
	r.directions = append(r.directions, direction)
	return twinrobot.ErrDiscoveryBlocked
}

func TestDiscoveryRetriesOnFreshFloorWhenBothLookDirectionsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchAfter: -1}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			if robot.moves == 1 {
				state.DiscoveryState, state.MotionRecoveryAllowed = 3, true
			}
			return state
		}
		robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if robot.moves == 2 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{}, nil
		}
		session := &robotSession{robot: &searchRobotWithoutTurnClearance{robot}, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || !slices.Equal(robot.directions, []int{0}) || robot.moves != 2 {
			t.Fatalf("state=%s looks=%v move starts=%d", session.searchState, robot.directions, robot.moves)
		}
	})
}

func TestDiscoveryUsesRemainingTurnsAfterTranslationLimit(t *testing.T) {
	t.Parallel()
	robot := &searchRobot{ready: true, matchAfter: -1}
	passiveMatches := 0
	robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
		if robot.moves == 3 {
			passiveMatches++
			if passiveMatches == 2 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
		}
		return twinrobot.SiteFusionReport{Message: "Need more observations"}, nil
	}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.moves != 3 || robot.discoveryAttempts != 3 || robot.turns != 3 || passiveMatches != 2 {
		t.Fatalf("movement budget reset during recovery: state=%s moves=%d attempts=%d turns=%d passive=%d", session.searchState, robot.moves, robot.discoveryAttempts, robot.turns, passiveMatches)
	}
	count := len(robot.matchTimes)
	if robot.matchTimes[count-1].Sub(robot.matchTimes[count-2]) < time.Second {
		t.Fatal("matching skipped the turn settle delay")
	}
}

func TestDiscoveryLooksFromTranslatedPositionAfterEarlierWallViews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchAfter: 6}
		robot.discoveryHook = func(int) error {
			if robot.turns == 4 && robot.moves == 0 {
				return nil
			}
			return twinrobot.ErrDiscoveryBlocked
		}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			state.Odometry.Position.X = .4 * float64(robot.moves)
			return state
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || robot.moves != 1 || robot.turns != 6 {
			t.Fatalf("state=%s moves=%d turns=%d: %s", session.searchState, robot.moves, robot.turns, session.searchMessage)
		}
	})
}

func TestDiscoveryEndsAfterFinalObservationsWithoutWaitingFiveMinutes(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint(stale), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true, matchAfter: -1}
				session := &robotSession{robot: robot, searchRoot: 1000000}
				robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					if stale && session.searchPhase == "waiting" {
						state.MeasurementsReady = false
					}
					return state
				}
				started := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
				if session.searchState != "failed" || robot.turns != 5 || robot.moves != 3 || robot.stopped == 0 {
					t.Fatalf("search budget/outcome incorrect: state=%s turns=%d moves=%d", session.searchState, robot.turns, robot.moves)
				}
				if time.Since(started) >= 30*time.Second || !strings.Contains(session.searchMessage, "exhausted its available viewpoints") || !strings.Contains(session.searchMessage, "Several room positions") {
					t.Fatalf("unproductive wait did not end with diagnosis: elapsed=%s message=%s", time.Since(started), session.searchMessage)
				}
			})
		})
	}
}

func TestDiscoveryRetriesLastBlockedHeadingWithFreshFloorWithoutAnotherTurn(t *testing.T) {
	t.Parallel()
	robot := &searchRobot{ready: true, matchOnMove: true}
	robot.discoveryHook = func(attempt int) error {
		if attempt <= 6 {
			return fmt.Errorf("%w: waiting for floor", twinrobot.ErrDiscoveryBlocked)
		}
		return nil
	}
	session := &robotSession{robot: robot, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "complete" || robot.turns != 5 || robot.moves != 1 || robot.discoveryAttempts != 7 {
		t.Fatalf("did not retry the current heading within turn budget: state=%s turns=%d moves=%d attempts=%d", session.searchState, robot.turns, robot.moves, robot.discoveryAttempts)
	}
	if robot.discoveryTimes[6].Sub(robot.discoveryTimes[5]) < 2*time.Second {
		t.Fatal("retried blocked movement without recovery delay")
	}
}

func TestLocalizationKeepsGatheringAtFinalView(t *testing.T) {
	for _, scenario := range []string{"second wall", "more surfaces", "independent view", "repeated wall"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &searchRobot{ready: true, matchAfter: -1}
				session := &robotSession{robot: r, searchRoot: 1}
				var finalStart time.Time
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					report := twinrobot.SiteFusionReport{Accepted: 60, Message: "Only parallel surface directions match."}
					fit := sitenav.RegistrationFit{Plausible: true, Directions: 1}
					report.Tracking.IndependentViews = 1
					if r.turns == 5 {
						if finalStart.IsZero() {
							finalStart = time.Now()
						}
						elapsed := time.Since(finalStart)
						if elapsed >= 6*time.Second {
							switch scenario {
							case "second wall":
								fit.Directions = 2
							case "more surfaces":
								report.Accepted = 80
							case "independent view":
								report.Tracking.IndependentViews = 2
							case "repeated wall":
								report.Accepted += len(r.visuals) % 5
							}
						}
						if elapsed >= 12*time.Second && scenario != "repeated wall" {
							report.Candidates = []twinrobot.SiteRobotCandidate{{X: 1}}
						}
					}
					report.Tracking.Fits = []sitenav.RegistrationFit{fit}
					return report, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				want := "complete"
				if scenario == "repeated wall" {
					want = "failed"
				}
				if session.searchState != want || r.moves != 3 || r.turns != 5 || time.Since(finalStart) > 20*time.Second {
					t.Fatalf("state %s, moves %d, turns %d, final view %s", session.searchState, r.moves, r.turns, time.Since(finalStart))
				}
			})
		})
	}
}

func TestCameraFallbackFollowsCompletedLidarMatch(t *testing.T) {
	for _, scenario := range []string{"unique", "ambiguous", "waiting"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true}
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				session := &robotSession{robot: robot, searchRoot: 1}
				robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					switch {
					case scenario == "waiting":
						return twinrobot.SiteFusionReport{WaitingForObservations: true}, nil
					case scenario == "unique" || robot.visuals[len(robot.visuals)-1] != nil:
						return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
					}
					return twinrobot.SiteFusionReport{Message: "Several room positions fit."}, nil
				}
				attempts := 0
				camera := func(context.Context, time.Time) (*sitenav.VisualHint, bool) {
					attempts++
					if len(robot.visuals) != 1 || robot.visuals[0] != nil {
						t.Fatal("camera preceded the LiDAR-only registration")
					}
					return &sitenav.VisualHint{Inliers: 20}, true
				}
				(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
				if (attempts == 1) != (scenario == "ambiguous") || robot.moves != 0 || robot.turns != 0 || (session.searchState == "complete") != (scenario != "waiting") {
					t.Fatalf("attempts %d, state %s, moves %d, turns %d", attempts, session.searchState, robot.moves, robot.turns)
				}
			})
		})
	}
}

// The Orin started five turns on November 28. Each was stopped by a fresh
// clearance check before it could give localization another view of the room.
func TestInterruptedLooksDoNotExhaustDistinctHeadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchAfter: -1, discoveryBlocked: true}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			state.Odometry.Yaw = float64(robot.turns%2) * 5 * math.Pi / 180
			if robot.turns > 0 {
				state.LookState = 3
				state.MotionRecoveryAllowed = true
				state.LastMotionFailure = "Look turn stopped: obstacle in the turning footprint."
			}
			return state
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if robot.turns != 5 || session.searchTurns != 5 || robot.moves != 0 || robot.stopped == 0 {
			t.Fatalf("unexpected motion: %d starts, %d reported, %d moves, stop %d", robot.turns, session.searchTurns, robot.moves, robot.stopped)
		}
		for _, want := range []string{"5 turn attempts", "0 new headings", "obstacle in the turning footprint", "blocked at 1 heading."} {
			if !strings.Contains(session.searchMessage, want) {
				t.Fatalf("missing %q in %q", want, session.searchMessage)
			}
		}
	})
}

func TestCameraFindsPoseAfterInterruptedTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, discoveryBlocked: true}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			// The first full turn fixes the preferred direction. The second
			// turn stops partway, across the odometry +/-pi boundary.
			degrees := []float64{105, 165, -170}
			state.Odometry.Yaw = degrees[min(robot.turns, 2)] * math.Pi / 180
			if robot.turns >= 2 {
				state.LookState, state.MotionRecoveryAllowed = 3, true
			}
			return state
		}
		robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			report := twinrobot.SiteFusionReport{Tracking: sitenav.TrackingResult{Fits: []sitenav.RegistrationFit{{Plausible: true}}}}
			if robot.visuals[len(robot.visuals)-1] != nil {
				report.Candidates = []twinrobot.SiteRobotCandidate{{X: 1}}
			}
			return report, nil
		}
		var cameraTurns []int
		camera := func(context.Context, time.Time) (*sitenav.VisualHint, bool) {
			cameraTurns = append(cameraTurns, robot.turns)
			if robot.turns == 2 {
				return &sitenav.VisualHint{Inliers: 20}, true
			}
			return nil, true
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
		if session.searchState != "complete" || !slices.Equal(cameraTurns, []int{0, 1, 2}) || robot.turns != 2 {
			t.Fatalf("state %s, camera attempts after turns %v, %d turns", session.searchState, cameraTurns, robot.turns)
		}
	})
}

func TestLocalizationReconsidersDirectionAfterMidTurnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, discoveryBlocked: true, matchAfter: 3}
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			if robot.turns == 2 {
				state.LookState, state.MotionRecoveryAllowed = 3, true
				state.Odometry.Yaw = -65 * math.Pi / 180
			}
			return state
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || !slices.Equal(robot.directions, []int{0, -1, 0}) {
			t.Fatalf("state %s, turn directions %v", session.searchState, robot.directions)
		}
	})
}

func TestLocalizationUsesNewlyClearPathAfterInterruptedTurnBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		robot := &searchRobot{ready: true, matchOnMove: true}
		var lastTurnStopped time.Time
		robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			state.Odometry.Yaw = float64(robot.turns%2) * .08
			if robot.turns > 0 {
				state.LookState, state.MotionRecoveryAllowed = 3, true
				state.LastMotionFailure = "Look turn stopped: occupied cell."
			}
			if robot.turns == 5 && lastTurnStopped.IsZero() {
				lastTurnStopped = time.Now()
			}
			return state
		}
		robot.discoveryHook = func(int) error {
			if lastTurnStopped.IsZero() || time.Since(lastTurnStopped) < 18*time.Second {
				return twinrobot.ErrDiscoveryBlocked
			}
			return nil
		}
		session := &robotSession{robot: robot, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || robot.turns != 5 || robot.moves != 1 {
			t.Fatalf("state %s, %d turns, %d moves", session.searchState, robot.turns, robot.moves)
		}
	})
}

// After four short looks, the Go2 on hardware started a fifth turn but
// measured only one degree before its clearance check stopped the turn.
func TestLocalizationContinuesAfterFiveShortLooks(t *testing.T) {
	for _, match := range []bool{true, false} {
		t.Run(fmt.Sprint(match), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true, matchAfter: -1, discoveryBlocked: true}
				robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					degrees := 150 + robot.turns*15
					if robot.turns >= 5 {
						degrees -= 16 // The fifth turn moved -1 degree.
					}
					state.Odometry.Yaw = math.Remainder(float64(degrees)*math.Pi/180, 2*math.Pi)
					if robot.turns == 5 {
						state.LookState, state.MotionRecoveryAllowed = 3, true
					}
					return state
				}
				session := &robotSession{robot: robot, searchRoot: 1}
				if match {
					robot.matchAfter = 9
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				if match {
					if session.searchState != "complete" || robot.turns != 9 {
						t.Fatalf("missed the later match: state=%s turns=%d", session.searchState, robot.turns)
					}
				} else if session.searchState != "failed" || robot.turns != 21 || robot.stopped == 0 {
					t.Fatalf("did not stop after the measured sweep: state=%s turns=%d", session.searchState, robot.turns)
				}
				if robot.moves != 0 {
					t.Fatalf("started %d moves despite blocked floor", robot.moves)
				}
			})
		})
	}
}

func TestExploringSearchSeeksSecondWall(t *testing.T) {
	for _, scenario := range []string{"second wall", "blocked", "stationary", "budget", "targeted look"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &searchRobot{ready: true, discoveryBlocked: scenario == "blocked"}
				r.statusHook = func(s twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					s.Odometry.Position.X = .35 * float64(r.moves)
					return s
				}
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					fit := sitenav.RegistrationFit{Valid: true, WallDirections: 1, Directions: 2}
					if scenario == "second wall" && r.moves >= 2 || scenario == "targeted look" && r.turns == 1 {
						fit.WallDirections = 2
					}
					report := twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: float64(len(r.matchTimes))}}, Tracking: sitenav.TrackingResult{Selected: 0, Fits: []sitenav.RegistrationFit{fit}}}
					if scenario == "targeted look" {
						report.LookScores = []float64{0, 1, 0}
					}
					return report, nil
				}
				const root = 1000000
				session := &robotSession{robot: r, searchRoot: root}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				(&Server{}).runRoomSearch(ctx, cancel, session, root, twinrobot.SiteFusionRequest{Explore: true}, nil, scenario == "stationary")
				want := map[string]int{"second wall": 2, "budget": 3}[scenario]
				if session.searchState != "complete" || r.moves != want || !session.pending.HasUniqueFit() ||
					session.pending.Candidates[0].X != float64(len(r.matchTimes)) {
					t.Fatalf("wrong end state: moves=%d, matches=%d, state=%s", r.moves, len(r.matchTimes), session.searchState)
				}
				if scenario == "blocked" && (r.discoveryAttempts != 1 || len(r.matchTimes) != 2 || session.pendingSequence != root+3) {
					t.Fatal("blocked step did not refresh candidate")
				}
				if scenario == "targeted look" && !slices.Equal(r.directions, []int{1}) {
					t.Fatal("did not turn toward the mapped cross wall")
				}
			})
		})
	}
}

type searchRobotWithClearSide struct {
	*searchRobot
	sidesteppedAt time.Time
}

func (r *searchRobotWithClearSide) RecoverySidestep(_, _ uint64) error {
	r.sidesteppedAt = time.Now()
	r.moves++
	return nil
}

func TestSearchTriesSidestepAfterRecoverableStop(t *testing.T) {
	for _, stopped := range []string{"discovery", "look"} {
		t.Run(stopped, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &searchRobotWithClearSide{searchRobot: &searchRobot{ready: true, matchAfter: -1, discoveryBlocked: stopped == "look"}}
				var stoppedAt time.Time
				r.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					if !r.sidesteppedAt.IsZero() || r.turns+r.moves == 0 {
						return state
					}
					if stoppedAt.IsZero() {
						stoppedAt = time.Now()
					}
					if stopped == "look" {
						state.LookState = 3
					} else {
						state.DiscoveryState = 3
					}
					state.MotionRecoveryAllowed = true
					// Hold back the fresh scan beyond the minimum settling time.
					if time.Since(stoppedAt) < 3*time.Second {
						state.ScanReceivedUnixNanos = stoppedAt.UnixNano()
					}
					return state
				}
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					if !r.sidesteppedAt.IsZero() {
						return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
					}
					return twinrobot.SiteFusionReport{}, nil
				}
				session := &robotSession{robot: r, searchRoot: 1}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				wantTurns := 0
				if stopped == "look" {
					wantTurns = 1
				}
				if session.searchState != "complete" || r.sidesteppedAt.Sub(stoppedAt) < 3*time.Second || r.turns != wantTurns || r.discoveryAttempts != 1 || session.searchMoves != r.moves {
					t.Fatalf("state %s, sidestep delay %v, turns %d, moves %d, ordinary attempts %d", session.searchState, r.sidesteppedAt.Sub(stoppedAt), r.turns, r.moves, r.discoveryAttempts)
				}
			})
		})
	}
}
