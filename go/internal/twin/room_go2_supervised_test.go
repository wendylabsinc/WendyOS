package twin

import (
	"errors"
	"testing"
)

func TestRoomGo2WaitsForVerifiedStream(t *testing.T) {
	s, d, q, id := roomControlsFixture(t)
	d.state.TimingUnavailable = true
	d.state.UsingArrivalTiming = true
	d.state.SupervisedArrival = true
	poll := func() roomControlReply { return s.useRoomControl(t.Context(), id, q) }
	if got := poll(); got.Terminal || got.Status != "blocked" || got.Token != "" || got.Pose != nil {
		t.Fatal(got)
	}
	d.state.SupervisedArrivalReady = true
	ready := poll()
	if !ready.Supervised || ready.MaxDistance != 2 || ready.Token == "" || ready.Status != "ready" || d.calls != 0 {
		t.Fatal(ready)
	}
	d.state.SupervisedArrivalReady = false
	x, y, h := 1., 2., 0.
	q.Action, q.Token, q.Sequence, q.X, q.Y, q.Floor = "move", ready.Token, 1, &x, &y, &h
	if got := poll(); got.Status != "blocked" || got.Token != "" || d.calls != 0 {
		t.Fatal(got)
	}
	d.state.SupervisedArrivalReady = true
	if got := poll(); got.Status != "blocked" || d.calls != 0 {
		t.Fatal("a stale click revived", got)
	}
}

func TestBlockedPollRevokesFloorClick(t *testing.T) {
	for _, fault := range []string{"lost timing", "thermal", "changed mode"} {
		t.Run(fault, func(t *testing.T) {
			s, d, q, id := roomControlsFixture(t)
			c := s.robots[q.Handle].roomControl
			d.state.TimingUnavailable, d.state.UsingArrivalTiming = true, true
			d.state.SupervisedArrival, d.state.SupervisedArrivalReady = true, true
			poll := func() roomControlReply { return s.useRoomControl(t.Context(), id, q) }
			first := poll()
			if first.Token == "" {
				t.Fatal(first)
			}
			switch fault {
			case "lost timing":
				d.state.SupervisedArrivalReady = false
			case "thermal":
				c.guard = func() error { return errors.New("checking temperature") }
			case "changed mode":
				d.state.TimingUnavailable, d.state.UsingArrivalTiming = false, false
			}
			if out := poll(); out.Token == first.Token || (fault != "changed mode" && out.Status != "blocked") {
				t.Fatal(out)
			}
			d.state.SupervisedArrivalReady = true
			c.guard = c.ctx.Err
			if recovered := poll(); recovered.Token == first.Token || recovered.Token == "" {
				t.Fatal(recovered)
			}
			x, y, h := 1., 2., 0.
			q.Action, q.Token, q.Sequence, q.X, q.Y, q.Floor = "move", first.Token, 1, &x, &y, &h
			if got := poll(); got.Status != "blocked" || d.calls != 0 {
				t.Fatal("previous readiness revived", got)
			}
		})
	}
}
