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

const stoppedViewTestReason = "Discovery stopped: heading drift 0.132 rad exceeds 0.100 rad."

type stoppedViewRobot struct {
	*searchRobot
	sequence, moveSequence uint64
	stopAt                 time.Time
	inputs                 []twinrobot.SiteFusionRequest
	finalMatchAt           time.Time
	finalReport            twinrobot.SiteFusionReport
	mutate                 func(*twinrobot.SiteRobotSnapshot)
	onMatch                func()
	check                  func() error
	look                   bool
}

func newStoppedViewRobot() *stoppedViewRobot {
	return &stoppedViewRobot{searchRobot: &searchRobot{ready: true, matchAfter: -1}, finalReport: twinrobot.SiteFusionReport{
		Message: "Position resolved.", Candidates: []twinrobot.SiteRobotCandidate{{X: 1}},
		Tracking: sitenav.TrackingResult{Selected: 0, Fits: []sitenav.RegistrationFit{{Valid: true}}},
	}}
}

func (r *stoppedViewRobot) Check() error {
	if r.check != nil {
		return r.check()
	}
	return nil
}

func (r *stoppedViewRobot) Status() twinrobot.SiteRobotSnapshot {
	s := r.searchRobot.Status()
	s.Odometry.Received = time.Now()
	s.CommandSequence = r.sequence
	s.OdometryEpoch = 7
	if r.moves+r.turns > 0 {
		s.Odometry.Position.X = .354
		s.Odometry.Yaw = .132
		s.DiscoveryState = 3
		s.LastMotionFailure = stoppedViewTestReason
		s.DiscoveryDiagnostics = &twinrobot.DiscoveryDiagnostics{
			DriftStop: true, Phase: "stopped", GuardReason: stoppedViewTestReason,
			Epoch: 7, CommandSequence: r.moveSequence, RecordedUnixNanos: r.stopAt.UnixNano(),
		}
		if r.look {
			s.DiscoveryState, s.DiscoveryDiagnostics = 0, nil
			s.LookState = 3
			s.Odometry.Position.X, s.Odometry.Yaw = .09, .5
			s.LookDiagnostics = &twinrobot.LookDiagnostics{
				DriftStop: true, GuardReason: stoppedViewTestReason,
				Epoch: 7, CommandSequence: r.moveSequence, RecordedUnixNanos: r.stopAt.UnixNano(),
			}
		}
		if r.mutate != nil {
			r.mutate(&s)
		}
	}
	return s
}

func (r *stoppedViewRobot) DiscoveryStep(sequence, root uint64) error {
	if r.look {
		return twinrobot.ErrDiscoveryBlocked
	}
	r.sequence, r.moveSequence, r.stopAt = sequence, sequence, time.Now()
	return r.searchRobot.DiscoveryStep(sequence, root)
}

func (r *stoppedViewRobot) Look(sequence uint64, direction int) error {
	r.sequence, r.moveSequence, r.stopAt = sequence, sequence, time.Now()
	return r.searchRobot.Look(sequence, direction)
}

func (r *stoppedViewRobot) FuseLocalization(sequence uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	r.inputs = append(r.inputs, input)
	if sequence <= r.sequence {
		return twinrobot.SiteFusionReport{}, errors.New("superseded")
	}
	r.sequence = sequence
	if r.moves+r.turns == 0 {
		return twinrobot.SiteFusionReport{}, nil
	}
	r.finalMatchAt = time.Now()
	if r.onMatch != nil {
		r.onMatch()
	}
	report := r.finalReport
	report.PoseCapturedUnixNanos = time.Now().UnixNano()
	return report, nil
}

func (r *stoppedViewRobot) Stop(sequence uint64) {
	r.sequence = sequence
	r.searchRobot.Stop(sequence)
}

func runStoppedViewSearch(t *testing.T, r *stoppedViewRobot, input twinrobot.SiteFusionRequest) *robotSession {
	t.Helper()
	session := &robotSession{robot: r, searchRoot: 1000000}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	(&Server{}).runSearch(ctx, cancel, session, session.searchRoot, input, r, nil)
	return session
}

func TestSearchMatchesOneFreshStoppedDriftView(t *testing.T) {
	for _, unique := range []bool{false, true} {
		t.Run(map[bool]string{false: "ambiguous", true: "unique"}[unique], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				if !unique {
					r.finalReport.Tracking.Fits[0].Valid = false
					r.finalReport.Message = "Another view is still required."
				}
				session := runStoppedViewSearch(t, r, twinrobot.SiteFusionRequest{Explore: true, Visual: &sitenav.VisualHint{}})
				want := "failed"
				if unique {
					want = "complete"
				}
				if session.searchState != want || !strings.Contains(session.searchMessage, stoppedViewTestReason) || !strings.Contains(string(session.searchReport), stoppedViewTestReason) {
					t.Fatalf("lost outcome/guard: state=%s message=%s report=%s", session.searchState, session.searchMessage, session.searchReport)
				}
				if r.moves != 1 || r.turns != 0 || len(r.inputs) != 2 || r.finalMatchAt.Sub(r.stopAt) < 2*time.Second {
					t.Fatalf("wrong attempts: moves=%d turns=%d matches=%d elapsed=%v", r.moves, r.turns, len(r.inputs), r.finalMatchAt.Sub(r.stopAt))
				}
				final := r.inputs[1]
				if !final.PreviewOnly || final.Explore || final.GatewayConfirms || final.Visual != nil || session.pendingSequence != 0 || session.pending.RequestConfirmation {
					t.Fatal("final observation retained motion, camera or confirmation authority")
				}
				if unique && r.stopped != 0 {
					t.Fatal("successful read-only match issued another command")
				}
			})
		})
	}
}

func TestStoppedDriftViewRejectsUnsafeOrSupersededState(t *testing.T) {
	cases := map[string]func(*twinrobot.SiteRobotSnapshot){
		"operator Stop":    func(s *twinrobot.SiteRobotSnapshot) { s.CommandSequence++ },
		"epoch":            func(s *twinrobot.SiteRobotSnapshot) { s.OdometryEpoch++ },
		"lease":            func(s *twinrobot.SiteRobotSnapshot) { s.OperatorLeaseExpired = true },
		"unconfirmed Stop": func(s *twinrobot.SiteRobotSnapshot) { s.StopUnconfirmed = true },
		"disconnected":     func(s *twinrobot.SiteRobotSnapshot) { s.Disconnected = true },
		"active motion":    func(s *twinrobot.SiteRobotSnapshot) { s.Moving = true },
		"stale pose":       func(s *twinrobot.SiteRobotSnapshot) { s.Odometry.Captured = time.Now().Add(-time.Second) },
		"stale scan": func(s *twinrobot.SiteRobotSnapshot) {
			s.ScanReceivedUnixNanos = time.Now().Add(-time.Second).UnixNano()
		},
		"posture": func(s *twinrobot.SiteRobotSnapshot) { s.Odometry.Roll = 1 },
		"rejected packet": func(s *twinrobot.SiteRobotSnapshot) {
			s.LatestObservationFault = &twinrobot.SiteObservationFault{At: time.Now(), Error: "posture fault"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.moves, r.sequence, r.moveSequence, r.stopAt = 1, 2, 2, time.Now()
				original := r.Status()
				r.mutate = func(s *twinrobot.SiteRobotSnapshot) {
					if time.Since(r.stopAt) >= 300*time.Millisecond {
						mutate(s)
					}
				}
				session := &robotSession{robot: r, searchRoot: 1}
				_, err := matchStoppedDriftView(t.Context(), session, 1, 3, twinrobot.SiteFusionRequest{Explore: true}, original, sitenav.Pose{})
				if err == nil || len(r.inputs) != 0 {
					t.Fatalf("unsafe final match: err=%v matches=%d", err, len(r.inputs))
				}
			})
		})
	}
}

func TestStoppedDriftViewRequiresNewStableCaptures(t *testing.T) {
	for _, name := range []string{"repeated pose", "repeated scan", "unsettled"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.moves, r.sequence, r.moveSequence, r.stopAt = 1, 2, 2, time.Now()
				original := r.Status()
				r.mutate = func(s *twinrobot.SiteRobotSnapshot) {
					switch name {
					case "repeated pose":
						s.Odometry.Captured = r.stopAt
					case "repeated scan":
						s.ScanReceivedUnixNanos = r.stopAt.UnixNano()
					case "unsettled":
						s.Odometry.Yaw = time.Since(r.stopAt).Seconds()
					}
				}
				session := &robotSession{robot: r, searchRoot: 1}
				_, err := matchStoppedDriftView(t.Context(), session, 1, 3, twinrobot.SiteFusionRequest{Explore: true}, original, sitenav.Pose{})
				if err == nil || len(r.inputs) != 0 || time.Since(r.stopAt) > 5*time.Second {
					t.Fatalf("unbounded or stale match: err=%v elapsed=%v", err, time.Since(r.stopAt))
				}
			})
		})
	}
}

func TestStoppedDriftViewFencesCancellationAndMatchRaces(t *testing.T) {
	for _, name := range []string{"cancel", "supersede", "owner expired", "Stop during match", "epoch during match", "motion during match"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStoppedViewRobot()
				r.moves, r.sequence, r.moveSequence, r.stopAt = 1, 2, 2, time.Now()
				original := r.Status()
				session := &robotSession{robot: r, searchRoot: 1}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r.check = func() error {
					if time.Since(r.stopAt) < 300*time.Millisecond {
						return nil
					}
					switch name {
					case "cancel":
						cancel()
					case "supersede":
						session.searchRoot = 2
					case "owner expired":
						return errors.New("owner expired")
					}
					return nil
				}
				r.onMatch = func() {
					switch name {
					case "Stop during match":
						r.sequence++
					case "epoch during match":
						r.mutate = func(s *twinrobot.SiteRobotSnapshot) { s.OdometryEpoch++ }
					case "motion during match":
						r.mutate = func(s *twinrobot.SiteRobotSnapshot) { s.Odometry.Position.X += .02 }
					}
				}
				_, err := matchStoppedDriftView(ctx, session, 1, 3, twinrobot.SiteFusionRequest{Explore: true}, original, sitenav.Pose{})
				if err == nil {
					t.Fatal("revoked or moving match accepted")
				}
			})
		})
	}
}

func TestStoppedDriftViewEligibilityDoesNotReinterpretOtherStops(t *testing.T) {
	r := newStoppedViewRobot()
	r.moves, r.sequence, r.moveSequence, r.stopAt = 1, 2, 2, time.Now()
	before := sitenav.Pose{Captured: time.Now().Add(-time.Second)}
	for _, name := range []string{"gateway confirms", "preview", "stationary request", "other guard", "same viewpoint", "operator Stop"} {
		t.Run(name, func(t *testing.T) {
			s := r.Status()
			input := twinrobot.SiteFusionRequest{Explore: true}
			switch name {
			case "gateway confirms":
				input.GatewayConfirms = true
			case "preview":
				input.PreviewOnly = true
			case "stationary request":
				input.Explore = false
			case "other guard":
				s.DiscoveryDiagnostics.DriftStop = false
			case "same viewpoint":
				s.Odometry.Position, s.Odometry.Yaw = before.Position, before.Yaw
			case "operator Stop":
				s.CommandSequence++
			}
			if stoppedDriftViewEligible(s, before, 7, input) {
				t.Fatal("unsupported final observation")
			}
		})
	}
}

func TestStoppedViewStatusDoesNotRenewOwnedHeartbeat(t *testing.T) {
	r := newStoppedViewRobot()
	r.sequence = 42
	// An ordinary owned Status would call the absent activeSearchOwner here.
	// The final observation must read the underlying controller instead.
	owned := &ownedLocalizationRobot{robotControl: r}
	if got := stoppedViewStatus(&robotSession{robot: owned}); got.CommandSequence != 42 {
		t.Fatal("did not read the underlying controller")
	}
}
