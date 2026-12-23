package services

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// Wait for the whole wave before releasing any uploads. Serial execution
// cannot satisfy this barrier when more than one stream is expected.
func releaseHostedWave(t *testing.T, s *heldIngest, n int, err error) map[string]heldUpload {
	t.Helper()
	wave := make(map[string]heldUpload, n)
	for range n {
		u := s.next(t)
		wave[u.id] = u
	}
	for _, u := range wave {
		u.release <- err
	}
	return wave
}

// A service restart interrupts several independent connections at once. Starting
// all the interrupted files together again can trigger the very same failure.
func TestHostedUploadReplaysInterruptedStreamsThenRestoresParallelism(t *testing.T) {
	w, s, _ := heldWorker(t, "a", "b", "c", "d", "e", "f", "g", "h")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pass := runHeldPass(ctx, w)
	stalled := releaseHostedWave(t, s, hostedStreams, status.Error(codes.Unavailable, "stream reset"))
	if err := <-pass; transportStalled(err) == nil {
		t.Fatalf("shared failure: %v", err)
	}
	for id := range stalled {
		if st := uploadState(t, w.manager, id); st.State != uploadStatePending || st.Attempts != 0 {
			t.Fatalf("%s after reset: %+v", id, st)
		}
	}

	// The service may still be restarting on the next pass. gRPC dials
	// lazily, so the first RPC can be the one that reports the outage.
	dial := w.factory
	offline := &beginErrorServer{fakeIngestServer: newFakeIngestServer(), err: status.Error(codes.Unavailable, "still offline")}
	client := startFakeIngest2(t, offline)
	w.factory = func(context.Context, ingestDestination) (cloudpb.DataIngestServiceClient, func(), error) {
		return client, func() {}, nil
	}
	if err := w.runPass(ctx); transportStalled(err) == nil || offline.calls.Load() != 1 {
		t.Fatalf("retry: %v, calls=%d", err, offline.calls.Load())
	}
	w.factory = dial
	s.connections.Clear()
	s.peak.Store(0)
	pass = runHeldPass(ctx, w)
	for range hostedStreams {
		u := s.next(t)
		if _, ok := stalled[u.id]; !ok {
			t.Fatalf("unexpected recovery %s", u.id)
		}
		delete(stalled, u.id)
		u.release <- nil
	}
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	if peak := s.peak.Load(); peak != 1 {
		t.Fatalf("replayed with %d streams", peak)
	}
	if s.dials.Load() != hostedStreams+1 || s.closes.Load() != s.dials.Load() {
		t.Fatalf("dials=%d closes=%d", s.dials.Load(), s.closes.Load())
	}

	pass = runHeldPass(ctx, w)
	releaseHostedWave(t, s, hostedStreams, nil)
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	if peak := s.peak.Load(); peak != hostedStreams {
		t.Fatalf("peak stayed at %d after recovery", peak)
	}
}

func TestHostedUploadReplayChecksCurrentCampaignPolicy(t *testing.T) {
	w, s, root := heldWorker(t, "a", "b")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pass := runHeldPass(ctx, w)
	releaseHostedWave(t, s, 2, status.Error(codes.Unavailable, "disconnected"))
	if err := <-pass; transportStalled(err) == nil {
		t.Fatal(err)
	}
	writeCampaign(t, root, "rolling", "manual", "")
	if err := w.runPass(ctx); err != nil {
		t.Fatal(err)
	}
	if s.dials.Load() != 2 {
		t.Fatal("retried manual campaign")
	}
	for _, id := range []string{"a", "b"} {
		if st := uploadState(t, w.manager, id); st.State != uploadStatePending || st.Attempts != 0 {
			t.Fatalf("%s after policy change: %+v", id, st)
		}
	}
}

func TestHostedUploadIsolatedStallCannotBlockOtherEpisodes(t *testing.T) {
	w, s, _ := heldWorker(t, "a", "b", "c", "d")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pass := runHeldPass(ctx, w)
	releaseHostedWave(t, s, hostedStreams, status.Error(codes.Unavailable, "stream reset"))
	if err := <-pass; transportStalled(err) == nil {
		t.Fatal(err)
	}
	s.connections.Clear()
	pass = runHeldPass(ctx, w)
	first := s.next(t)
	first.release <- status.Error(codes.Unavailable, "reset while already serial")
	select {
	case unexpected := <-s.starts:
		t.Fatalf("started %s while retrying %s", unexpected.id, first.id)
	case err := <-pass:
		if transportStalled(err) == nil {
			t.Fatalf("retry: %v", err)
		}
	}
	if st := uploadState(t, w.manager, first.id); st.Attempts != 0 {
		t.Fatalf("retry spent attempts: %+v", st)
	}
	s.connections.Clear()
	pass = runHeldPass(ctx, w)
	releaseHostedWave(t, s, hostedStreams, nil)
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
}

func TestHostedUploadReplayExpiresDuringPersistentOutage(t *testing.T) {
	w, s, _ := heldWorker(t, "a", "b", "c", "d", "e")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pass := runHeldPass(ctx, w)
	releaseHostedWave(t, s, hostedStreams, status.Error(codes.Unavailable, "stream reset"))
	if err := <-pass; transportStalled(err) == nil {
		t.Fatal(err)
	}
	s.connections.Clear()
	// Even a route that reports Unavailable forever for a single
	// manifest must eventually let the normal dispatcher try others.
	future := time.Now().Add(transferRequeueInterval)
	w.now = func() time.Time { return future }
	pass = runHeldPass(ctx, w)
	releaseHostedWave(t, s, hostedStreams, nil)
	s.next(t).release <- nil
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
}
