package twin

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestSearchMatchesOneStoppedLookView(t *testing.T) {
	for _, unique := range []bool{false, true} {
		t.Run(map[bool]string{false: "ambiguous", true: "unique"}[unique], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.look = true
				r.finalReport.Tracking.Fits[0].Valid = unique
				session := runStoppedViewSearch(t, r, twinrobot.SiteFusionRequest{Explore: true})
				want := "failed"
				if unique {
					want = "complete"
				}
				if session.searchState != want || !strings.Contains(session.searchMessage, stoppedViewTestReason) || !strings.Contains(string(session.searchReport), stoppedViewTestReason) {
					t.Fatalf("lost outcome/guard: state=%s message=%s report=%s", session.searchState, session.searchMessage, session.searchReport)
				}
				if r.moves != 0 || r.turns != 1 || len(r.inputs) != 2 || r.finalMatchAt.Sub(r.stopAt) < 2*time.Second {
					t.Fatalf("wrong attempts: moves=%d turns=%d matches=%d elapsed=%v", r.moves, r.turns, len(r.inputs), r.finalMatchAt.Sub(r.stopAt))
				}
				if !r.inputs[1].PreviewOnly || r.inputs[1].Explore || session.pendingSequence != 0 || session.pending.RequestConfirmation || unique && r.stopped != 0 {
					t.Fatal("final Look observation retained movement/confirmation authority")
				}
			})
		})
	}
}

func TestStoppedLookViewDoesNotReuseRevokedOrInsufficientTurn(t *testing.T) {
	cases := map[string]func(*twinrobot.SiteRobotSnapshot){
		"wrong-way classification": func(s *twinrobot.SiteRobotSnapshot) { s.LookDiagnostics.DriftStop = false },
		"not distinct":             func(s *twinrobot.SiteRobotSnapshot) { s.Odometry.Yaw = .179 },
		"operator Stop":            func(s *twinrobot.SiteRobotSnapshot) { s.CommandSequence++ },
		"epoch":                    func(s *twinrobot.SiteRobotSnapshot) { s.OdometryEpoch++ },
		"lease":                    func(s *twinrobot.SiteRobotSnapshot) { s.OperatorLeaseExpired = true },
		"unconfirmed Stop":         func(s *twinrobot.SiteRobotSnapshot) { s.StopUnconfirmed = true; s.Disconnected = true },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.look, r.mutate = true, mutate
				session := runStoppedViewSearch(t, r, twinrobot.SiteFusionRequest{Explore: true})
				if session.searchState != "failed" || len(r.inputs) != 1 || r.moves != 0 || r.turns != 1 {
					t.Fatalf("unsupported Look view: state=%s inputs=%d moves=%d turns=%d", session.searchState, len(r.inputs), r.moves, r.turns)
				}
			})
		})
	}
}

func TestStoppedLookViewRechecksFencesDuringSettling(t *testing.T) {
	for _, name := range []string{"Stop", "stale", "posture", "different stop", "old scan", "returned to previous view"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.look, r.turns, r.sequence, r.moveSequence, r.stopAt = true, 1, 2, 2, time.Now()
				original := r.Status()
				r.mutate = func(s *twinrobot.SiteRobotSnapshot) {
					if time.Since(r.stopAt) < 300*time.Millisecond {
						return
					}
					switch name {
					case "Stop":
						s.CommandSequence++
					case "stale":
						s.Odometry.Received = time.Now().Add(-time.Second)
					case "posture":
						s.Odometry.Pitch = 1
					case "different stop":
						s.LookDiagnostics.RecordedUnixNanos++
					case "old scan":
						s.ScanReceivedUnixNanos = r.stopAt.UnixNano()
					case "returned to previous view":
						s.Odometry.Yaw = .1
					}
				}
				session := &robotSession{robot: r, searchRoot: 1}
				if _, err := matchStoppedDriftView(t.Context(), session, 1, 3, twinrobot.SiteFusionRequest{Explore: true}, original, sitenav.Pose{}); err == nil || len(r.inputs) != 0 {
					t.Fatalf("invalid stopped Look matched: err=%v matches=%d", err, len(r.inputs))
				}
			})
		})
	}
}

func TestDiscoveryTurnFinalViewRequiresMeasuredSeparation(t *testing.T) {
	for _, yaw := range []float64{.138, .212} {
		t.Run(map[float64]string{.138: "insufficient", .212: "distinct"}[yaw], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.mutate = func(s *twinrobot.SiteRobotSnapshot) { s.Odometry.Position.X, s.Odometry.Yaw = .107, yaw }
				session := runStoppedViewSearch(t, r, twinrobot.SiteFusionRequest{Explore: true})
				want, matches := "failed", 1
				if yaw >= .18 {
					want, matches = "complete", 2
				}
				if session.searchState != want || len(r.inputs) != matches || r.moves != 1 || r.turns != 0 {
					t.Fatalf("unmeasured viewpoint credited: state=%s matches=%d", session.searchState, len(r.inputs))
				}
			})
		})
	}
}
