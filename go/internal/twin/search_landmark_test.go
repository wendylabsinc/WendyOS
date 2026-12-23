package twin

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type landmarkSearchRobot struct {
	*searchRobot
	blockPreferred bool
	lookAttempts   []int
}

func (r *landmarkSearchRobot) Status() twinrobot.SiteRobotSnapshot {
	state := r.searchRobot.Status()
	state.ObservationRevision = uint64(1 + r.moves + r.turns)
	return state
}

func (r *landmarkSearchRobot) Look(sequence uint64, direction int) error {
	r.lookAttempts = append(r.lookAttempts, direction)
	if r.blockPreferred && direction == -1 {
		return twinrobot.ErrDiscoveryBlocked
	}
	return r.searchRobot.Look(sequence, direction)
}

func TestLandmarkLookThenExplore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocked bool
	}{
		{"unresolved after preferred look", false},
		{"preferred look blocked", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}, blockPreferred: tc.blocked}
				session := &robotSession{robot: r, searchRoot: 1}
				matchedAfterLook := false
				r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
					if r.moves == 1 {
						return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 2}}}, nil
					}
					matchedAfterLook = r.turns != 0
					// The same direction still scores highest on the next scan. It
					// must not starve exploration or become a localization result.
					return twinrobot.SiteFusionReport{
						Message:             "Several room positions still fit.",
						LookScores:          []float64{0, 0, 1},
						ObservationRevision: r.Status().ObservationRevision,
						Tracking: sitenav.TrackingResult{Selected: -1, Fits: []sitenav.RegistrationFit{
							{Plausible: true}, {Plausible: true},
						}},
					}, nil
				}
				r.discoveryHook = func(int) error {
					if !slices.Equal(r.lookAttempts, []int{-1}) {
						t.Fatalf("expected one preferred look before trying a translation, got %v", r.lookAttempts)
					}
					if !tc.blocked && !matchedAfterLook {
						t.Fatal("translation started before matching the new view")
					}
					if len(session.pending.Candidates) != 0 || session.pendingSequence != 0 {
						t.Fatal("a suggested landmark produced a pending pose")
					}
					return nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
				wantTurns := 1
				if tc.blocked {
					wantTurns = 0
				}
				if session.searchState != "complete" || r.turns != wantTurns || session.searchTurns != wantTurns ||
					r.moves != 1 || session.searchMoves != 1 || len(session.pending.Candidates) != 1 || session.pending.Candidates[0].X != 2 {
					t.Fatalf("state %s, attempted looks %v, started turns %d, moves %d, pending %+v",
						session.searchState, r.lookAttempts, session.searchTurns, session.searchMoves, session.pending.Candidates)
				}
			})
		})
	}
}

func TestLandmarkLookSkipsPreviouslyObservedBearing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &landmarkSearchRobot{searchRobot: &searchRobot{ready: true, discoveryAllowedTurns: map[int]bool{1: true}}}
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			if r.moves > 0 {
				return twinrobot.SiteFusionReport{Candidates: []twinrobot.SiteRobotCandidate{{X: 2}}}, nil
			}
			report := twinrobot.SiteFusionReport{ObservationRevision: r.Status().ObservationRevision, Tracking: sitenav.TrackingResult{Selected: -1}}
			if r.turns == 1 {
				// The ordinary sweep reached -60 degrees. Looking left now would
				// return to the very first observation without translating.
				report.LookScores = []float64{0, 1, 0}
			}
			return report, nil
		}
		session := &robotSession{robot: r, searchRoot: 1}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		(&Server{}).search(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true})
		if session.searchState != "complete" || !slices.Equal(r.lookAttempts, []int{0}) || r.moves != 1 {
			t.Fatalf("state %s, look directions %v, moves %d", session.searchState, r.lookAttempts, r.moves)
		}
	})
}

type landmarkCameraOwner struct {
	*activeOwnerTest
	search *landmarkSearchRobot
}

func (o *landmarkCameraOwner) Status() twinrobot.SiteRobotSnapshot { return o.search.Status() }
func (o *landmarkCameraOwner) LookForLocalization(seq uint64, direction int) error {
	return o.search.Look(seq, direction)
}
func (o *landmarkCameraOwner) FuseLocalization(seq uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	return o.search.FuseLocalization(seq, input)
}

func TestLandmarkLookChecksCameraWithoutPlausibleLidarFit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &landmarkSearchRobot{searchRobot: &searchRobot{ready: true}}
		hint := &sitenav.VisualHint{Inliers: 30}
		checkedLidar := false
		r.fusionHook = func() (twinrobot.SiteFusionReport, error) {
			report := twinrobot.SiteFusionReport{Frame: "room/frame", ObservationRevision: r.Status().ObservationRevision}
			switch {
			case r.turns == 0:
				report.Tracking = sitenav.TrackingResult{Selected: -1, Fits: []sitenav.RegistrationFit{{Plausible: true}, {Plausible: true}}}
				report.LookScores = []float64{0, 0, 1}
			case r.visuals[len(r.visuals)-1] == hint:
				report.Candidates = []twinrobot.SiteRobotCandidate{{X: 3}}
			default:
				report.Tracking = sitenav.TrackingResult{Selected: -1}
				checkedLidar = true
			}
			return report, nil
		}
		var cameraTurns []int
		var initialView time.Time
		camera := func(_ context.Context, viewStarted time.Time) (*sitenav.VisualHint, bool) {
			cameraTurns = append(cameraTurns, r.turns)
			if r.turns == 0 {
				initialView = viewStarted
				return nil, true
			}
			if !checkedLidar || !viewStarted.After(initialView) {
				t.Fatal("camera did not request fresh frames after matching LiDAR at the new heading")
			}
			return hint, true
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		owner := &landmarkCameraOwner{activeOwnerTest: &activeOwnerTest{ctx: ctx}, search: r}
		record := &localizationDiagnostics{}
		session := &robotSession{robot: &ownedLocalizationRobot{robotControl: r, activeSearchOwner: owner, diagnostics: record}, searchRoot: 1}
		(&Server{}).searchWithCamera(ctx, cancel, session, 1, twinrobot.SiteFusionRequest{Explore: true}, camera)

		if session.searchState != "complete" || !slices.Equal(cameraTurns, []int{0, 1}) ||
			!slices.Equal(r.lookAttempts, []int{-1}) || owner.moves != 0 ||
			len(session.pending.Candidates) != 1 || session.pending.Candidates[0].X != 3 {
			t.Fatalf("state %s, camera checks at turns %v, look directions %v, moves %d, candidates %+v",
				session.searchState, cameraTurns, r.lookAttempts, owner.moves, session.pending.Candidates)
		}
		if len(record.Headings) != 2 {
			t.Fatalf("recorded %d headings, want 2", len(record.Headings))
		}
		want := landmarkLookDiagnostics{Frame: "room/frame", ObservationRevision: 1, Degrees: -60, PreferredScore: 1}
		if look := record.Headings[0].LandmarkLook; look == nil || *look != want || record.Headings[1].LandmarkLook != nil {
			t.Fatalf("landmark decision belongs to its originating heading: %+v", record.Headings)
		}
	})
}
