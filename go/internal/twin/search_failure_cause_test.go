package twin

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestSearchOwnerExpiryPreservesBlockedFloorReason(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	robot := &searchRobot{ready: true, matchAfter: -1}
	robot.discoveryHook = func(int) error {
		return fmt.Errorf("%w: LiDAR floor coverage is incomplete", twinrobot.ErrDiscoveryBlocked)
	}
	robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
		if robot.turns > 0 {
			cancel()
			state.Disconnected = true
			state.Message = context.DeadlineExceeded.Error()
		}
		return state
	}
	session := &robotSession{robot: robot, searchRoot: 1}
	(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
	if session.searchState != "failed" || !strings.Contains(session.searchMessage, "LiDAR floor coverage is incomplete") || !strings.Contains(session.searchMessage, "Several room positions still fit") {
		t.Fatalf("lost reason on owner expiry: %s", session.searchMessage)
	}
	if robot.discoveryAttempts == 0 || session.searchMoves != 0 {
		t.Fatalf("a viewpoint rejected before dispatch counted as a start: attempts=%d starts=%d", robot.discoveryAttempts, session.searchMoves)
	}
}

func TestSearchPreservesLatchedMotionCauseAfterLaterPacketRejection(t *testing.T) {
	for _, motion := range []string{"turn", "viewpoint"} {
		for _, cause := range []string{"latched", "legacy", "disconnected"} {
			t.Run(motion+"/"+cause, func(t *testing.T) {
				robot := &searchRobot{ready: true, matchAfter: -1}
				want := "Discovery stopped: an obstacle overlaps the movement area."
				if motion == "turn" {
					want = "Look turn stopped: obstacle in the turning footprint."
				}
				terminalCause := want
				robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					if robot.moves == 0 && robot.turns == 0 {
						return state
					}
					if motion == "turn" {
						state.LookState = 3
					} else {
						state.DiscoveryState = 3
					}
					state.LastMotionFailure = terminalCause
					// A later rejected packet changes the legacy message and retained
					// diagnostic, despite currently fresh usable telemetry.
					state.Message = "LiDAR needs fresh, timestamped Go2 odometry."
					state.LatestObservationFault = &twinrobot.SiteObservationFault{At: time.Now().Add(-time.Minute), Error: state.Message}
					state.ReadinessMessage = "Fresh Go2 odometry and LiDAR measurements."
					if cause == "legacy" {
						state.LastMotionFailure = ""
						state.Message = terminalCause
					}
					if cause == "disconnected" {
						state.Disconnected = true
						state.Message = "Go2 observation stream disconnected."
					}
					return state
				}
				if cause == "disconnected" {
					want = "Go2 observation stream disconnected."
				}
				session := &robotSession{robot: robot, searchRoot: 1000000}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				(&Server{}).search(ctx, cancel, session, 1000000, twinrobot.SiteFusionRequest{Explore: motion == "viewpoint"})
				if session.searchState != "failed" || session.searchMessage != want || robot.stopped == 0 {
					t.Fatalf("lost actual failure: state=%s message=%q want=%q", session.searchState, session.searchMessage, want)
				}
				if motion == "turn" && robot.turns != 1 || motion == "viewpoint" && robot.moves != 1 {
					t.Fatal("failure retried motion")
				}
				if session.searchTurns != robot.turns || session.searchMoves != robot.moves {
					t.Fatalf("a start that later stopped was lost from the command counts: turns=%d moves=%d", session.searchTurns, session.searchMoves)
				}
			})
		}
	}
}

func TestDesktopSearchKeepsMatchingAfterUnconfirmedStop(t *testing.T) {
	for _, tc := range []struct {
		stage        string
		turns, moves int
	}{
		{"setup", 0, 0},
		{"turn", 1, 0},
		{"viewpoint", 0, 1},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true}
				pending := func() bool { return tc.stage == "setup" || robot.turns+robot.moves > 0 }
				robot.statusHook = func(s twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					if pending() {
						s.Pose, s.StopUnconfirmed, s.MeasurementsReady = true, true, false
						s.DiscoveryState, s.LookState = 3, 3
					}
					return s
				}
				session := &robotSession{robot: robot, searchRoot: 1}
				matches := 0
				robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					if pending() {
						matches++
						if session.searchPhase != "observing" {
							t.Fatalf("search phase during matching: %q", session.searchPhase)
						}
						if matches == 2 {
							return twinrobot.SiteFusionReport{
								Candidates: []twinrobot.SiteRobotCandidate{{X: 1}},
								Tracking:   sitenav.TrackingResult{Selected: 0, Fits: []sitenav.RegistrationFit{{Valid: true}}},
							}, nil
						}
					}
					return twinrobot.SiteFusionReport{}, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				(&Server{}).runRoomSearch(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: tc.stage == "viewpoint"}, nil, false)
				if matches != 2 || session.searchState != "complete" || !session.pending.HasUniqueFit() || session.pending.RequestConfirmation {
					t.Fatalf("missing manual preview: matches=%d state=%s pending=%+v", matches, session.searchState, session.pending)
				}
				if robot.stopped != 0 || robot.turns != tc.turns || robot.moves != tc.moves {
					t.Fatalf("unexpected commands: turns=%d moves=%d stop=%d", robot.turns, robot.moves, robot.stopped)
				}
			})
		})
	}
}

type stopRetryTestRobot struct {
	*searchRobot
	retries []time.Time
}

func (r *stopRetryTestRobot) RetryUnconfirmedStop(uint64) {
	r.retries = append(r.retries, time.Now())
}

func TestDesktopSearchRetriesStopWithBackoffAndKeepsMatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &stopRetryTestRobot{searchRobot: &searchRobot{ready: true}}
		r.statusHook = func(s twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			s.StopUnconfirmed = len(r.retries) < 3
			s.Pose, s.MeasurementsReady = true, !s.StopUnconfirmed
			return s
		}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if len(r.retries) == 3 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{}, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		session := &robotSession{robot: r, searchRoot: 1}
		(&Server{}).runSearch(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, r, nil)
		if len(r.retries) != 3 || r.turns != 0 || r.moves != 0 || session.searchState != "complete" {
			t.Fatalf("stop retries=%v turns=%d moves=%d state=%s", r.retries, r.turns, r.moves, session.searchState)
		}
		if r.retries[1].Sub(r.retries[0]) < 2*time.Second || r.retries[2].Sub(r.retries[1]) < 4*time.Second {
			t.Fatalf("Stop retries failed to back off: %v", r.retries)
		}
	})
}

func TestPositionSearchResumesAfterMapHeartbeatReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &searchRobot{ready: true, matchAfter: -1}
		var expires time.Time
		r.statusHook = func(s twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			if r.turns == 1 {
				if expires.IsZero() {
					expires = time.Now().Add(3 * time.Second)
				}
				s.OperatorLeaseExpired = time.Now().Before(expires)
				s.LookState, s.LastMotionFailure = 3, twinrobot.MovementLeaseLostMessage
			}
			return s
		}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if r.turns == 1 {
				if time.Now().Before(expires) {
					t.Fatal("matched before the operator returned")
				}
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{}, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		session := &robotSession{robot: r, searchRoot: 1}
		(&Server{}).runRoomSearch(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{}, nil, false)
		if session.searchState != "complete" || r.turns != 1 || r.moves != 0 || r.stopped != 0 {
			t.Fatalf("failed to continue original mission: %+v", session.searchMessage)
		}
	})
}
