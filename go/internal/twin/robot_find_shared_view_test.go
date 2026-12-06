package twin

import (
	"context"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// The controller found room for an 18° left turn on measured floor, but
// every translated viewpoint failed its stopping sweep.
type partialViewOwner struct {
	objectSearchTestOwner
	stepSequence, lookSequence uint64
}

func (o *partialViewOwner) DiscoveryStep(sequence uint64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stepSequence = sequence
	return twinrobot.ErrDiscoveryBlocked
}

func (o *partialViewOwner) Look(sequence uint64, _ int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lookSequence = sequence
	o.turns++
	o.state.LookState, o.state.LookDirection = 2, 1
	o.state.Yaw = 18 * math.Pi / 180
	return nil
}

func TestActiveObjectSearchFindsOnFreshViewAfterSharedPartialTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		owner := &partialViewOwner{}
		owner.state.MeasurementsReady = true
		session := &robotSession{robot: &setupTestRobot{state: owner.state}, serial: "go2"}
		server := &Server{Context: ctx, observers: map[string]*robotSession{"go2": session}}
		request := robotCommandRequest{Serial: "go2", Action: "find_active", RequestID: "partial-turn", Query: "blue chair"}
		result, launch := server.prepareActiveObjectSearchUsing(ctx, session, request, &objectSearchTestVision{seenAt: 2}, func(context.Context, robotControl) (activeObjectOwner, error) {
			return owner, nil
		})
		if result.State != "running" || launch == nil {
			t.Fatal(result)
		}
		job := session.activeObject
		launch()
		first := awaitObjectToken(t, job)
		time.Sleep(time.Nanosecond)
		firstCapture := time.Now().UnixNano()
		if w := submitObjectTestView(server, job, first, firstCapture); w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
		second := awaitObjectToken(t, job)
		if second == first {
			t.Fatal("the turn reused the first camera demand")
		}
		if w := submitObjectTestView(server, job, second, firstCapture); w.Code == http.StatusOK {
			t.Fatal("pre-turn frame accepted at new heading")
		}
		time.Sleep(time.Nanosecond)
		if w := submitObjectTestView(server, job, second, time.Now().UnixNano()); w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
		result = awaitObjectResult(t, server, job, false)
		search := result.ObjectSearch
		if result.State != "completed" || search == nil || !search.Seen || search.Navigable ||
			search.Views != 2 || search.Viewpoints != 1 || search.Turns != 1 {
			t.Fatalf("unexpected object search: state=%s, progress=%+v", result.State, search)
		}
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if owner.stepSequence == 0 || owner.lookSequence <= owner.stepSequence || owner.moves != 0 ||
			owner.turns != 1 || owner.retreats != 0 || !owner.closed {
			t.Fatalf("unexpected motion: step sequence=%d, look sequence=%d, moves=%d, turns=%d, retreats=%d, closed=%v",
				owner.stepSequence, owner.lookSequence, owner.moves, owner.turns, owner.retreats, owner.closed)
		}
	})
}
