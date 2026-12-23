package twinrobot

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestOperatorRoomReviewOnlyConfirmsMeasuredStationaryFit(t *testing.T) {
	input, cloud := passiveLocalizationFixture(true)
	r, driver := readySiteRobot()
	r.frame = ""
	r.commandSequence = 123
	r.observed.Surfaces = cloud
	grid := r.observed.Grid
	r.observed.Grid = sitenav.Grid{}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan struct{})
	refresh := func(now time.Time) {
		r.observed.Pose.Received = now
		r.observed.Pose.Captured = now
		r.observed.CloudAt = now
		r.heartbeat = now
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				r.mu.Lock()
				refresh(now)
				r.mu.Unlock()
			}
		}
	}()
	result, choices := r.LocalizeForOperator(ctx, input)
	cancel()
	<-done
	if result.State != "rejected" || result.Snapshot.Aligned || len(driver.commands) > 0 || len(choices) < 2 {
		t.Fatalf("state=%s message=%s got %d choices, aligned=%t, commands=%d", result.State, result.Message, len(choices), result.Snapshot.Aligned, len(driver.commands))
	}
	ctx = t.Context()
	if _, err := choices[0].Current(ctx); err == nil {
		t.Fatal("no floor grid")
	}
	r.observed.Grid = grid
	refresh(time.Now())
	var fit RoomPositionReview
	for _, choice := range choices {
		pose, err := choice.Current(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if math.Hypot(pose.X-2.1, pose.Z+3.2) < .15 && math.Abs(math.Remainder(pose.Yaw-.7, 2*math.Pi)) < .1 {
			fit = choice
		}
	}
	if fit == nil {
		t.Fatalf("no matching fit among %d", len(choices))
	}
	if fit.Confirm(ctx, "wrong/revision") == nil {
		t.Fatal("wrong floor accepted")
	}
	for _, fault := range []string{"canceled", "moved", "turned", "epoch", "sequence", "intent", "motion", "expired", "stale", "hot-stop", "disconnected", "obstacle", "lost-clock"} {
		t.Run(fault, func(t *testing.T) {
			fresh := *fit.(*roomPositionReview)
			obs := r.observed
			defer func() {
				r.moving = false
				r.stopUnconfirmed = false
				r.streamDisconnected = false
				r.observed = obs
			}()
			testCtx, stop := context.WithCancel(ctx)
			defer stop()
			switch fault {
			case "canceled":
				stop()
			case "moved":
				r.observed.Pose.Position.X += .09
			case "turned":
				r.observed.Pose.Yaw += .15
			case "epoch":
				fresh.epoch++
			case "sequence":
				fresh.sequence++
			case "intent":
				fresh.generation++
			case "motion":
				r.moving = true
			case "expired":
				fresh.match.created = time.Now().Add(-9 * time.Second)
			case "stale":
				r.observed.CloudAt = time.Time{}
			case "hot-stop":
				r.stopUnconfirmed = true
			case "disconnected":
				r.streamDisconnected = true
			case "obstacle":
				r.observed.Grid.Obstacles = map[sitenav.Cell]bool{{}: true}
			case "lost-clock":
				r.observed.TimingUnavailable = true
				r.observed.UsingArrivalTime = true
			}
			if _, err := fresh.Current(testCtx); err == nil || fresh.Confirm(testCtx, input.Frame) == nil || r.frame != "" || len(driver.commands) != 0 {
				t.Fatal("invalid confirmation")
			}
		})
	}
	refresh(time.Now())
	if err := fit.Confirm(ctx, input.Frame); err != nil {
		t.Fatal(err)
	}
	if r.frame != input.Frame || len(driver.commands) > 0 || r.moving {
		t.Fatal("confirmation must establish alignment without movement")
	}
	for _, choice := range choices {
		if choice.Confirm(ctx, input.Frame) == nil {
			t.Fatal("reused a consumed solve")
		}
	}
}
