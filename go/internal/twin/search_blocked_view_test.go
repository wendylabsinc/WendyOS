package twin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type blockedViewRobot struct{ *searchRobot }

func (r blockedViewRobot) Look(uint64, int) error { return twinrobot.ErrDiscoveryBlocked }

func TestBlockedLocalizationRecovery(t *testing.T) {
	for _, scenario := range []string{"unchanged", "scan-lost", "camera", "growing", "cap", "floor-clears"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				age := func() time.Duration { return time.Since(start) }
				r := blockedViewRobot{&searchRobot{ready: true, matchAfter: -1, discoveryBlocked: true}}
				session := &robotSession{robot: r, searchRoot: 1}
				// November 27: 129 surfaces initially, 143 after 22 seconds, 160
				// after 39 and a unique candidate after 54, without any motion.
				surfaces := func() int {
					if scenario == "cap" {
						return 129 + int(age()/time.Second)*10
					}
					if scenario == "growing" {
						switch {
						case age() >= 54*time.Second:
							return 173
						case age() >= 39*time.Second:
							return 160
						case age() >= 22*time.Second:
							return 143
						}
					}
					return 129
				}
				r.statusHook = func(state twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
					state.ObservationRevision = uint64(surfaces())
					if scenario == "scan-lost" && session.searchPhase == "waiting" {
						state.MeasurementsReady = false
					}
					if scenario == "floor-clears" && age() > 5*time.Second {
						r.discoveryBlocked = false
					}
					return state
				}
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					report := twinrobot.SiteFusionReport{Accepted: surfaces(), ObservationRevision: uint64(surfaces()), Message: "Several room positions still fit."}
					if scenario == "camera" && r.visuals[len(r.visuals)-1] != nil || scenario == "growing" && surfaces() == 173 || scenario == "floor-clears" && r.moves == 1 {
						report.Candidates = []twinrobot.SiteRobotCandidate{{X: 1}}
					}
					return report, nil
				}
				calls := 0
				camera := func(ctx context.Context, _ time.Time) (*sitenav.VisualHint, bool) {
					calls++
					if scenario == "camera" {
						return &sitenav.VisualHint{Inliers: 20}, true
					}
					return nil, true
				}
				budget := 5 * time.Minute
				if scenario == "cap" {
					budget = 120 * time.Second
				}
				ctx, cancel := context.WithTimeout(context.Background(), budget)
				defer cancel()
				(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
				switch scenario {
				case "camera", "growing", "floor-clears":
					if session.searchState != "complete" || r.stopped != 0 {
						t.Fatalf("lost recoverable match after %v: %s", age(), session.searchMessage)
					}
					if scenario == "camera" && (calls != 1 || r.moves != 0 || len(r.visuals) != 2) {
						t.Fatalf("camera retry: %d pairs, %d moves, %d matches", calls, r.moves, len(r.visuals))
					}
				default:
					limit := localizationBlockedObservationWindow
					if scenario == "cap" {
						limit = budget
					}
					if session.searchState != "failed" || r.stopped == 0 || age() < limit || age() > limit+time.Second || (scenario != "cap" && !strings.Contains(session.searchMessage, "Reposition Go2")) {
						t.Fatalf("bad recovery outcome after %v: %s", age(), session.searchMessage)
					}
					if scenario == "unchanged" && (calls != 1 || len(r.visuals) != 1) {
						t.Fatalf("repeated identical evidence: %d camera retries, %d matches", calls, len(r.visuals))
					}
				}
			})
		})
	}
}

func TestBlockedLocalizationCancelDuringCameraRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := blockedViewRobot{&searchRobot{ready: true, matchAfter: -1, discoveryBlocked: true}}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithCancel(context.Background())
		camera := func(attempt context.Context, _ time.Time) (*sitenav.VisualHint, bool) {
			cancel()
			<-attempt.Done()
			return nil, false
		}
		(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)
		if !errors.Is(ctx.Err(), context.Canceled) || r.stopped == 0 || r.moves != 0 || session.searchState != "failed" {
			t.Fatalf("camera retry outlived cancellation: %s", session.searchMessage)
		}
	})
}
