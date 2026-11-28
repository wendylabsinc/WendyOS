package twin

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestLocalizationCameraCoversLaterViews(t *testing.T) {
	type view struct{ turns, moves int }
	for _, tc := range []struct {
		name       string
		mayMove    bool
		recognizes func(view) bool
	}{
		{"second translated view", true, func(v view) bool { return v.moves == 2 && v.turns == 2 }},
		{"distinct later heading", false, func(v view) bool { return v.turns >= 4 }},
		{"ambiguous at every heading", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				robot := &searchRobot{ready: true, discoveryBlocked: !tc.mayMove, discoveryAllowedTurns: map[int]bool{0: true, 2: true}}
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
				camera := func(context.Context) *sitenav.VisualHint {
					v := view{robot.turns, robot.moves}
					checks = append(checks, v)
					if tc.recognizes != nil && tc.recognizes(v) {
						return &sitenav.VisualHint{Inliers: 30}
					}
					return nil
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				input := twinrobot.SiteFusionRequest{Explore: true, Visual: camera(ctx)}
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
