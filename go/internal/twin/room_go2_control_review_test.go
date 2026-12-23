package twin

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type testControlFit struct {
	driver    *testRoomDriver
	frame     string
	rejected  bool
	invalid   bool
	confirmed int
	entered   chan struct{}
	resume    chan struct{}
}

func (f *testControlFit) Current(ctx context.Context) (twinrobot.SiteRobotCandidate, error) {
	if f.invalid {
		return twinrobot.SiteRobotCandidate{}, errors.New("The Go2 changed position.")
	}
	return twinrobot.SiteRobotCandidate{X: 1, Z: -1, Yaw: math.Pi*2 + .02}, ctx.Err()
}
func (f *testControlFit) Confirm(ctx context.Context, frame string) error {
	if f.entered != nil {
		close(f.entered)
		<-f.resume
	}
	if f.rejected || frame != f.frame || ctx.Err() != nil {
		return errors.New("fit no longer matches")
	}
	f.confirmed++
	f.driver.state.Aligned = true
	f.driver.state.Ready = true
	return nil
}
func fixtureForFloorReview(t *testing.T) (*Server, *testRoomDriver, roomControlRequest, string, *testControlFit) {
	t.Helper()
	s, d, q, id := roomControlsFixture(t)
	d.state.Aligned = false
	d.state.Ready = false
	d.state.ScanReady = true
	d.state.IdleMeasurementsReady = true
	d.state.SupervisedArrival = true
	d.state.SupervisedArrivalReady = true
	d.state.UsingArrivalTiming = true
	d.state.TimingUnavailable = true
	fit := &testControlFit{driver: d, frame: q.Frame}
	s.robots[q.Handle].roomControl.choices = map[string]twinrobot.RoomPositionReview{"opaque-choice": fit}
	return s, d, q, id, fit
}
func operatorRequest(t *testing.T, s *Server, id string, q roomControlRequest) roomControlRequest {
	t.Helper()
	reply := s.useRoomControl(t.Context(), id, q)
	if reply.Status != "review" || reply.Token == "" || reply.Handle != q.Handle || !reply.Supervised || reply.MaxDistance != twinrobot.MaxSupervisedLegMeters || reply.Pose != nil || len(reply.Positions) != 1 {
		t.Fatalf("invalid preview %+v", reply)
	}
	choice := reply.Positions[0]
	if choice.Pose.X != 1 || choice.Pose.Y != 1 || math.Abs(choice.Pose.Heading-.02) > .001 {
		t.Fatal(choice)
	}
	next := s.useRoomControl(t.Context(), id, q)
	if len(next.Positions) != 1 || choice.ID != next.Positions[0].ID || next.Token != reply.Token {
		t.Fatal("the current solve changed under a poll")
	}
	x, y, h := 1., 2., 0.
	q.Action, q.Token, q.ConfirmPosition, q.Sequence = "move", reply.Token, choice.ID, 1
	q.X, q.Y, q.Floor = &x, &y, &h
	return q
}
func TestGo2FloorReviewOnlyExplicitChoiceUsesGuardedRoute(t *testing.T) {
	s, d, q, id, fit := fixtureForFloorReview(t)
	click := operatorRequest(t, s, id, q)
	if fit.confirmed != 0 || d.calls != 0 || d.state.Aligned {
		t.Fatal("poll confirmed or moved")
	}
	for _, key := range []string{"", "unknown"} {
		wrong := click
		wrong.ConfirmPosition = key
		if got := s.useRoomControl(t.Context(), id, wrong); got.Status != "blocked" || fit.confirmed != 0 || d.calls != 0 {
			t.Fatal(got)
		}
	}
	if got := s.useRoomControl(t.Context(), id, click); got.Status != "moving" || fit.confirmed != 1 || d.calls != 1 || d.x != 1 || d.z != -2 {
		t.Fatal(got, fit.confirmed, d.calls)
	}
	if got := s.useRoomControl(t.Context(), id, click); got.Status != "blocked" || fit.confirmed != 1 || d.calls != 1 {
		t.Fatal("replayed click", got)
	}
}
func TestGo2FloorReviewChecksCurrentScopeAndReadiness(t *testing.T) {
	for _, fault := range []string{"elapsed", "fault", "prior-grant", "serial", "different model", "floor", "moving", "lost lease", "stale", "clock", "hot", "canceled", "new match", "lost position", "release"} {
		t.Run(fault, func(t *testing.T) {
			s, d, q, id, fit := fixtureForFloorReview(t)
			click := operatorRequest(t, s, id, q)
			c := s.robots[q.Handle].roomControl
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch fault {
			case "elapsed":
				c.tokenAt = time.Now().Add(-4 * time.Second)
			case "fault":
				d.state.StopUnconfirmed = true
			case "prior-grant":
				click.Token = "wrong"
			case "serial":
				click.Serial = "another"
			case "different model":
				click.Digest = "changed"
			case "floor":
				*click.Floor = 4
			case "moving":
				d.state.Moving = true
			case "lost lease":
				d.state.OperatorLeaseExpired = true
			case "stale":
				d.state.SupervisedArrivalReady = false
			case "clock":
				d.state.UsingArrivalTiming = false
				d.state.TimingUnavailable = false
			case "hot":
				c.guard = func() error { return errors.New("too hot") }
			case "canceled":
				cancel()
			case "new match":
				d.state.Aligned = true
			case "lost position":
				fit.rejected = true
			case "release":
				q.Action = "release"
				s.useRoomControl(ctx, id, q)
			}
			if got := s.useRoomControl(ctx, id, click); got.Status != "blocked" || fit.confirmed != 0 || d.calls != 0 {
				t.Fatalf("%+v confirmations %d commands %d", got, fit.confirmed, d.calls)
			}
		})
	}
}
func TestGo2FloorReviewRevokesExpiredPreviewAndExplainsSensorWait(t *testing.T) {
	s, d, q, id, fit := fixtureForFloorReview(t)
	click := operatorRequest(t, s, id, q)
	fit.invalid = true
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || got.Reason != "The Go2 changed position." || got.Token != "" {
		t.Fatal(got)
	}
	if got := s.useRoomControl(t.Context(), id, click); got.Status != "blocked" || d.calls != 0 || fit.confirmed != 0 {
		t.Fatal(got)
	}
	d.state.SupervisedArrivalReady = false
	d.state.SupervisedArrivalWait = "Waiting for distinct maps."
	if got := s.useRoomControl(t.Context(), id, q); got.Reason != d.state.SupervisedArrivalWait || got.Token != "" {
		t.Fatal(got)
	}
}
func TestGo2FloorReviewStopWinsDuringApproval(t *testing.T) {
	s, d, q, id, fit := fixtureForFloorReview(t)
	click := operatorRequest(t, s, id, q)
	fit.entered, fit.resume = make(chan struct{}), make(chan struct{})
	result := make(chan roomControlReply, 1)
	go func() { result <- s.useRoomControl(t.Context(), id, click) }()
	select {
	case <-fit.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("did not reach confirmation")
	}
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "confirming" || got.Handle != q.Handle || got.Token != "" {
		t.Errorf("overlapping poll: %+v", got)
	}
	q.Action, q.Sequence = "stop", 2
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "stopped" {
		t.Error(got)
	}
	close(fit.resume)
	if got := <-result; got.Status != "blocked" || d.calls != 0 || fit.confirmed != 0 {
		t.Fatal(got)
	}
}
