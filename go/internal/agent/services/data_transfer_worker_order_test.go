package services

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

func TestHostedUploadClosesRecentGapsAcrossRefreshAndPasses(t *testing.T) {
	clip := func(i int) string { return fmt.Sprintf("clip-%03d", i) }
	var ids []string
	for i := range 36 {
		ids = append(ids, clip(i))
	}
	w, s, root := heldWorker(t, ids...)
	add := func(id, campaign string) {
		writeFixtureEpisode(t, root, id, campaign, "pending", map[string][]byte{"events.jsonl": []byte(id)})
	}
	// The initial boundary must count only due, eligible recordings.
	writeCampaign(t, root, "private", "manual", "")
	add("manual", "private")
	add("later", "rolling")
	if _, err := w.manager.UpdateUploadState("later", func(u *data.WorkflowState) { u.NextAttemptUnixNanos = time.Now().Add(time.Hour).UnixNano() }); err != nil {
		t.Fatal(err)
	}
	tick := make(chan time.Time, 1)
	w.newTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pass := runHeldPass(ctx, w)
	held := map[string]chan error{}
	for range hostedStreams {
		start := s.next(t)
		held[start.id] = start.release
	}
	for _, i := range []int{35, 0, 20, 21} {
		if held[clip(i)] == nil {
			t.Fatalf("first four claims: %v, missing %d", held, i)
		}
	}
	// More than the entire original recent window arrives while all four
	// streams are held. Refresh for each free slot and make just one stream
	// finish repeatedly. It must handle all three priorities on its own.
	for i := 36; i < 60; i++ {
		add(clip(i), "rolling")
	}
	add("manual-refresh", "private")
	writeCampaign(t, root, "capped", "always", "262144")
	add("capped-refresh", "capped")
	deployUploadCampaign(t, w.manager, "other", "always", "different.example")
	add("another-route", "other")
	release := held[clip(35)]
	for turn, want := range []int{59, 22, 23, 24, 58, 25, 26, 27, 57, 1, 28, 29, 56, 30, 31, 32, 55, 33, 34, 36} {
		tick <- time.Now()
		release <- nil
		next := s.next(t)
		if next.id != clip(want) {
			t.Fatalf("claim %d = %s, want %s", turn+5, next.id, clip(want))
		}
		release = next.release
	}
	release <- nil
	for _, i := range []int{0, 20, 21} {
		held[clip(i)] <- nil
	}
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		want := uploadStatePending
		if i < 2 || (i >= 20 && i <= 36) || i >= 55 {
			want = uploadStateUploaded
		}
		if got := uploadState(t, w.manager, clip(i)).State; got != want {
			t.Fatalf("after bounded pass %s is %s, want %s", clip(i), got, want)
		}
	}
	for _, id := range []string{"manual", "manual-refresh", "capped-refresh", "later", "another-route"} {
		if state := uploadState(t, w.manager, id); state.State != uploadStatePending || state.Attempts != 0 {
			t.Fatalf("ineligible %s changed: %+v", id, state)
		}
	}
	if s.peak.Load() != hostedStreams || s.dials.Load() != hostedStreams || s.closes.Load() != hostedStreams {
		t.Fatalf("peak %d dials %d closes %d", s.peak.Load(), s.dials.Load(), s.closes.Load())
	}

	// Recomputing a sliding recent window here would abandon 37 and 38.
	// Keep the next route manual so this pass exercises only hosted work.
	writeCampaign(t, root, "other", "manual", "")
	writeCampaign(t, root, "capped", "manual", "")
	for i := 60; i <= 80; i++ {
		add(clip(i), "rolling")
	}
	pass = runHeldPass(ctx, w)
	next := map[string]bool{}
	for range hostedStreams {
		next[s.next(t).id] = true
	}
	cancel()
	if err := <-pass; !errors.Is(err, context.Canceled) {
		t.Fatalf("second pass cancellation: %v", err)
	}
	for _, i := range []int{80, 2, 37, 38} {
		if !next[clip(i)] {
			t.Fatalf("next pass got %v, missing %s", next, clip(i))
		}
	}
}

func TestHostedUploadOrderUsesSpareCapacityAndBoundedTail(t *testing.T) {
	var order hostedUploadOrder
	var queue []data.Manifest
	for i := range 24 {
		queue = append(queue, data.Manifest{ID: fmt.Sprint(i), StartedUnixNanos: int64(i)})
	}
	order.anchor(t.Context(), queue, func(m data.Manifest) bool { return m.StartedUnixNanos >= 8 })
	if order.anchored {
		t.Fatal("ineligible episodes switched a small queue into backlog mode")
	}
	order.anchor(t.Context(), queue, func(m data.Manifest) bool { return m.StartedUnixNanos < 20 })
	if !order.anchored || order.from != 4 {
		t.Fatalf("wrong boundary: %+v", order)
	}
	// Even a freshness turn can be used to drain old episodes if no
	// recording in the recent window is pending.
	pending := order.split(queue[:4])
	for i := range 4 {
		mf, ok := pending.pop(order, 0)
		if !ok || mf.ID != fmt.Sprint(i) {
			t.Fatalf("old-only claim %d: %s %v", i, mf.ID, ok)
		}
		order.claimed()
	}
	if _, ok := pending.pop(order, 0); ok {
		t.Fatal("empty queue returned a claim")
	}
	order.turn = 1
	pending = order.split(queue[4:8])
	mf, ok := pending.pop(order, 0)
	if !ok || mf.ID != "4" {
		t.Fatalf("old turn with only recent work: %s %v", mf.ID, ok)
	}
}

func TestHostedUploadOrderBoundsTiedCaptureTimes(t *testing.T) {
	var order hostedUploadOrder
	var queue []data.Manifest
	for i := 19; i >= 0; i-- {
		queue = append(queue, data.Manifest{ID: fmt.Sprintf("clip-%02d", i), StartedUnixNanos: 1234})
	}
	pending := order.prepare(t.Context(), queue, func(data.Manifest) bool { return true })
	if len(pending.older) != 4 || len(pending.recent) != hostedRecentEpisodes || pending.recent[0].ID != "clip-04" {
		t.Fatalf("same-time split: %+v, %d old / %d recent", order, len(pending.older), len(pending.recent))
	}
	// Complete the recording at the boundary, keeping epochs and IDs stable.
	queue = append(queue[:4], queue[5:]...)
	pending = order.prepare(t.Context(), queue, func(data.Manifest) bool {
		t.Fatal("moved the boundary after a successful upload")
		return true
	})
	if len(pending.older) != 4 || len(pending.recent) != hostedRecentEpisodes-1 || pending.recent[0].ID != "clip-05" {
		t.Fatalf("moved the same-time boundary: %+v", order)
	}
}

func TestHostedUploadRestoresSmallQueuePairing(t *testing.T) {
	w, s, _ := heldWorker(t, "a", "b", "c", "d", "e", "f", "g", "h")
	prior := hostedUploadOrder{anchored: true, from: 1, turn: 5}
	w.hostedOrder = prior
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pass := runHeldPass(ctx, w)
	held := map[string]bool{}
	for range hostedStreams {
		held[s.next(t).id] = true
	}
	cancel()
	if err := <-pass; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !held["a"] || !held["b"] || !held["g"] || !held["h"] || w.hostedOrder != prior {
		t.Fatalf("small pairing %v, retained order %+v", held, w.hostedOrder)
	}
}
