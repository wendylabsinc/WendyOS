package twin

import (
	"context"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestLocalizationCameraCoversLaterViews(t *testing.T) {
	type view struct{ turns, moves int }
	for _, tc := range []struct {
		name        string
		mayMove     bool
		lookDegrees int
		recognizes  func(view) bool
	}{
		{"second translated view", true, 60, func(v view) bool { return v.moves == 2 && v.turns == 2 }},
		{"distinct later heading", false, 60, func(v view) bool { return v.turns >= 4 }},
		{"shortened looks", false, 15, func(v view) bool { return v.turns >= 10 }},
		{"ambiguous at every heading", false, 60, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true, discoveryBlocked: !tc.mayMove, discoveryAllowedTurns: map[int]bool{0: true, 2: true}}
				robot.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					state.Odometry.Yaw = float64(-robot.turns*tc.lookDegrees) * math.Pi / 180
					return state
				}
				session := &robotSession{robot: robot, searchRoot: 1}
				robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					report := twinrobot.SiteFusionReport{Message: "Several room positions still fit.", Tracking: sitenav.TrackingResult{
						Selected: -1, Fits: []sitenav.RegistrationFit{{Plausible: true}, {Plausible: true}},
					}}
					if robot.visuals[len(robot.visuals)-1] != nil {
						report.Candidates = []twinrobot.SiteRobotCandidate{{X: 1}}
					}
					return report, nil
				}
				var checks []view
				camera := func(context.Context, time.Time) (*sitenav.VisualHint, bool) {
					v := view{robot.turns, robot.moves}
					checks = append(checks, v)
					if tc.recognizes != nil && tc.recognizes(v) {
						return &sitenav.VisualHint{Inliers: 30}, true
					}
					return nil, true
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				input := twinrobot.SiteFusionRequest{Explore: true}
				(&Server{}).searchWithCamera(ctx, cancel, session, 1, input, camera)

				if len(checks) > 4 {
					t.Fatalf("exceeded four camera checks: %v", checks)
				}
				if tc.recognizes != nil {
					if session.searchState != "complete" || !tc.recognizes(checks[len(checks)-1]) || len(session.pending.Candidates) != 1 {
						t.Fatalf("missed available landmark: checks=%v state=%s", checks, session.searchState)
					}
				} else if session.searchState != "failed" || robot.stopped == 0 || len(session.pending.Candidates) != 0 {
					t.Fatalf("unverified scene must end unresolved: checks=%v state=%s", checks, session.searchState)
				}
				if !tc.mayMove {
					if robot.moves != 0 || len(checks) != 4 || checks[3].turns-checks[2].turns < 2 {
						t.Fatalf("expected the last check at a distinct later heading on blocked floor: checks=%v moves=%d", checks, robot.moves)
					}
				}
			})
		})
	}
}

func TestFinalViewAllowsTimeForFreshCameraEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &searchRobot{ready: true, matchAfter: -1}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if r.visuals[len(r.visuals)-1] != nil {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{Message: "Only parallel wall directions match."}, nil
		}
		calls := 0
		camera := func(ctx context.Context, _ time.Time) (*sitenav.VisualHint, bool) {
			calls++
			if r.turns == 0 {
				return nil, true
			}
			select {
			case <-time.After(12 * time.Second):
				return &sitenav.VisualHint{Inliers: 30}, true
			case <-ctx.Done():
				return nil, true
			}
		}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
		if calls != 2 || session.searchState != "complete" || r.moves != 3 || r.turns != 5 {
			t.Fatalf("camera calls %d, search %s, moves %d, turns %d", calls, session.searchState, r.moves, r.turns)
		}
	})
}

func TestWeakParallelWallFitChecksCameraFromDifferentBearing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &searchRobot{ready: true, discoveryBlocked: true}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if r.visuals[len(r.visuals)-1] != nil {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 1}}}, nil
			}
			return twinrobot.SiteFusionReport{Tracking: sitenav.TrackingResult{
				Selected: -1, Fits: []sitenav.RegistrationFit{{WallDirections: 1, Directions: 1}},
			}}, nil
		}
		var checks []int
		camera := func(context.Context, time.Time) (*sitenav.VisualHint, bool) {
			checks = append(checks, r.turns)
			if r.turns == 2 {
				return &sitenav.VisualHint{Inliers: 30}, true
			}
			return nil, true
		}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
		if session.searchState != "complete" || r.moves != 0 || !slices.Equal(checks, []int{0, 2}) {
			t.Fatalf("state=%s moves=%d camera checks at turns %v", session.searchState, r.moves, checks)
		}
	})
}
