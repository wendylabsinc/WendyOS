package twin

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func corroborationReport() twinrobot.SiteFusionReport {
	return twinrobot.SiteFusionReport{Tracking: sitenav.TrackingResult{Selected: -1,
		Fits: []sitenav.RegistrationFit{{Valid: true, Plausible: true, NeedsCorroboration: true}}}}
}

type corroborationSearchRobot struct {
	*landmarkSearchRobot
	lookError error
	onLook    func()
}

func (r *corroborationSearchRobot) Look(sequence uint64, direction int) error {
	r.lookAttempts = append(r.lookAttempts, direction)
	if r.onLook != nil {
		r.onLook()
	}
	if r.lookError != nil {
		return r.lookError
	}
	return r.searchRobot.Look(sequence, direction)
}

func TestCorroborationLookBeforeDiscovery(t *testing.T) {
	for _, scenario := range []string{"new view", "partial look", "clearance rejected", "observations unavailable", "repeated scans", "landmark preferred"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}}
				if scenario == "partial look" {
					r.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
						state.Odometry.Yaw = -float64(r.turns) * 20 * math.Pi / 180
						return state
					}
				}
				if scenario == "clearance rejected" || scenario == "repeated scans" {
					r.lookError = twinrobot.ErrDiscoveryBlocked
				} else if scenario == "observations unavailable" {
					r.lookError = twinrobot.ErrObservationUnavailable
				}
				matchedAfterLook := false
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					if r.moves > 0 {
						return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 2}}}, nil
					}
					matchedAfterLook = r.turns > 0
					report := corroborationReport()
					report.ObservationRevision = r.Status().ObservationRevision
					if scenario == "landmark preferred" {
						report.LookScores = []float64{0, 0, 1}
					}
					return report, nil
				}
				r.discoveryHook = func(attempt int) error {
					wantSide := 0
					if scenario == "landmark preferred" {
						wantSide = -1
					}
					if !slices.Equal(r.lookAttempts, []int{wantSide}) {
						t.Fatalf("expected one preferred Look before Discovery, got %v", r.lookAttempts)
					}
					if r.lookError == nil && !matchedAfterLook {
						t.Fatal("Discovery ran before matching the turned view")
					}
					if scenario == "repeated scans" && attempt < 3 {
						return twinrobot.ErrObservationUnavailable
					}
					return nil
				}
				session := &robotSession{robot: r, searchRoot: 1}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				if session.searchState != "complete" || r.moves != 1 || len(r.lookAttempts) != 1 {
					t.Fatalf("state=%s, moves=%d, looks=%v", session.searchState, r.moves, r.lookAttempts)
				}
			})
		})
	}
}

func TestCorroborationLookRequiresUnconfirmedEvidenceAndNewHeading(t *testing.T) {
	pose := sitenav.Pose{}
	for _, tc := range []struct {
		name   string
		change func(*twinrobot.SiteFusionReport)
		views  searchViewpoints
		side   int
		prefer bool
	}{
		{name: "both headings new", views: searchViewpoints{pose}, prefer: true},
		{name: "left visited", views: searchViewpoints{pose, nominalLookTarget(pose, 1)}, side: -1, prefer: true},
		{name: "right visited", views: searchViewpoints{pose, nominalLookTarget(pose, -1)}, side: 1, prefer: true},
		{name: "both visited", views: searchViewpoints{nominalLookTarget(pose, 1), nominalLookTarget(pose, -1)}},
		{name: "selected", change: func(r *twinrobot.SiteFusionReport) { r.Tracking.Selected = 0 }},
		{name: "invalid", change: func(r *twinrobot.SiteFusionReport) { r.Tracking.Fits[0].Valid = false }},
		{name: "no corroboration need", change: func(r *twinrobot.SiteFusionReport) { r.Tracking.Fits[0].NeedsCorroboration = false }},
		{name: "waiting for observations", change: func(r *twinrobot.SiteFusionReport) { r.WaitingForObservations = true }},
		{name: "no fits", change: func(r *twinrobot.SiteFusionReport) { r.Tracking.Fits = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := corroborationReport()
			if tc.change != nil {
				tc.change(&report)
			}
			if side, prefer := tc.views.corroborationLook(pose, report); side != tc.side || prefer != tc.prefer {
				t.Fatalf("side=%d prefer=%v, want %d/%v", side, prefer, tc.side, tc.prefer)
			}
		})
	}
}

func TestCorroborationLookLeavesOrdinarySearchUnchanged(t *testing.T) {
	for _, scenario := range []string{"invalid", "no corroboration need", "already confident"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}}
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					report := corroborationReport()
					if scenario == "already confident" || r.moves > 0 {
						report.Tracking.Selected = 0
						report.Candidates = []twinrobot.SiteRobotCandidate{{X: 2}}
					} else if scenario == "invalid" {
						report.Tracking.Fits[0].Valid = false
					} else {
						report.Tracking.Fits[0].NeedsCorroboration = false
					}
					return report, nil
				}
				session := &robotSession{robot: r, searchRoot: 1}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				wantMoves := 1
				if scenario == "already confident" {
					wantMoves = 0
				}
				if session.searchState != "complete" || len(r.lookAttempts) != 0 || r.moves != wantMoves {
					t.Fatalf("state=%s looks=%v moves=%d", session.searchState, r.lookAttempts, r.moves)
				}
			})
		})
	}
}

func TestCorroborationLookCannotReplayAfterOperatorStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}, lookError: twinrobot.ErrDiscoveryBlocked}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) { return corroborationReport(), nil }
		ctx, cancel := context.WithCancel(t.Context())
		session := &robotSession{robot: r, searchRoot: 1, searchCancel: cancel}
		// Operator Stop cancels this search before the next observation/retry.
		r.onLook = session.searchCancel
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if !errors.Is(ctx.Err(), context.Canceled) || len(r.lookAttempts) != 1 || r.moves != 0 || r.discoveryAttempts != 0 || r.stopped == 0 {
			t.Fatalf("Stop replayed motion: looks=%v attempts=%d moves=%d stop=%d", r.lookAttempts, r.discoveryAttempts, r.moves, r.stopped)
		}
	})
}

func TestCorroborationLookAllowsOneAttemptAtTranslatedStance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}}
		r.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			state.Odometry.Position.X = .4 * float64(r.moves)
			return state
		}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if r.moves == 2 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 2}}}, nil
			}
			return corroborationReport(), nil
		}
		r.discoveryHook = func(attempt int) error {
			if len(r.lookAttempts) != attempt {
				t.Fatalf("expected one preferred look at each stance: attempts=%d looks=%v", attempt, r.lookAttempts)
			}
			return nil
		}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || r.moves != 2 || len(r.lookAttempts) != 2 {
			t.Fatalf("state=%s moves=%d looks=%v", session.searchState, r.moves, r.lookAttempts)
		}
	})
}

func TestCorroborationLookBlockedPreflightsStayBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true, discoveryBlocked: true}}, lookError: twinrobot.ErrDiscoveryBlocked}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) { return corroborationReport(), nil }
		r.discoveryHook = func(attempt int) error {
			// After the single preference is consumed, each ordinary retry gets
			// its translation opportunity before trying another ordinary Look.
			if len(r.lookAttempts) != attempt {
				t.Fatalf("preferred look starved translation: looks=%v attempts=%d", r.lookAttempts, attempt)
			}
			return nil
		}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		start := time.Now()
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "failed" || r.moves != 0 || r.turns != 0 || r.stopped == 0 || time.Since(start) > localizationBlockedObservationWindow+time.Second {
			t.Fatalf("unbounded preflight retries after %v: state=%s moves=%d turns=%d", time.Since(start), session.searchState, r.moves, r.turns)
		}
	})
}

func TestCorroborationLookCannotReopenFinalObservationWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &corroborationSearchRobot{landmarkSearchRobot: &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}}
		session := &robotSession{robot: r, searchRoot: 1}
		var finalWindow time.Time
		checkedOrdinaryLook := false
		r.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
			if finalWindow.IsZero() && session.searchPhase == "waiting" && r.turns == 5 && r.moves == 3 {
				finalWindow = time.Now()
			}
			if !finalWindow.IsZero() {
				// Measured drift makes old bearings no longer cover this stance.
				// It must not grant a new preferred Look inside the final window.
				state.Odometry.Position.X = .25
			}
			return state
		}
		r.onLook = func() {
			if !finalWindow.IsZero() {
				if !checkedOrdinaryLook {
					// The existing ordinary retry may subsequently switch to
					// automatic direction after a blocked Look. Its first
					// attempt must retain the ordinary direction, not gain a
					// new automatic corroboration preference at the drifted XY.
					if got := r.lookAttempts[len(r.lookAttempts)-1]; got != -1 {
						t.Fatalf("final observation window granted a new preferred Look: direction=%d", got)
					}
					checkedOrdinaryLook = true
				}
				r.lookError = twinrobot.ErrDiscoveryBlocked
			}
		}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) { return corroborationReport(), nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if finalWindow.IsZero() || !checkedOrdinaryLook || session.searchState != "failed" || r.moves != 3 || r.turns != 5 || r.stopped == 0 || time.Since(finalWindow) > localizationFinalObservationWindow+time.Second {
			t.Fatalf("final window lost: began=%v checked=%v state=%s moves=%d turns=%d age=%v", finalWindow, checkedOrdinaryLook, session.searchState, r.moves, r.turns, time.Since(finalWindow))
		}
	})
}
