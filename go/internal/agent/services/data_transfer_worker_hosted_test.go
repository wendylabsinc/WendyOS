package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// Hold each episode's last acknowledgement independently on a real in-memory
// gRPC connection. Identical paths with different payloads exercise isolation.
type heldUpload struct {
	id      string
	release chan error
}

type heldIngest struct {
	cloudpb.UnimplementedDataIngestServiceServer
	starts chan heldUpload
	active atomic.Int32
	peak   atomic.Int32
}

func (s *heldIngest) BeginEpisodeUpload(context.Context, *cloudpb.BeginEpisodeUploadRequest) (*cloudpb.BeginEpisodeUploadResponse, error) {
	return &cloudpb.BeginEpisodeUploadResponse{State: cloudpb.EpisodeState_EPISODE_STATE_UPLOADING}, nil
}

func (s *heldIngest) UploadEpisodeChunk(stream grpc.BidiStreamingServer[cloudpb.EpisodeChunk, cloudpb.EpisodeChunkAck]) error {
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for peak := s.peak.Load(); n > peak && !s.peak.CompareAndSwap(peak, n); peak = s.peak.Load() {
	}
	chunk, err := stream.Recv()
	if err != nil {
		return err
	}
	id := chunk.GetEpisodeId()
	if id != string(chunk.GetData()) || !chunk.GetEof() || chunk.GetPath() != "events.jsonl" {
		return status.Error(codes.InvalidArgument, "mixed episode bytes")
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "expected exactly one file")
	}
	start := heldUpload{id, make(chan error, 1)}
	s.starts <- start
	select {
	case <-stream.Context().Done():
		return stream.Context().Err()
	case err := <-start.release:
		if err != nil {
			return err
		}
	}
	return stream.Send(&cloudpb.EpisodeChunkAck{
		EpisodeId: id, Path: chunk.GetPath(), ReceivedOffset: uint64(len(id)), CommittedOffset: uint64(len(id)),
	})
}

func (s *heldIngest) CommitEpisode(context.Context, *cloudpb.CommitEpisodeRequest) (*cloudpb.CommitEpisodeResponse, error) {
	return &cloudpb.CommitEpisodeResponse{State: cloudpb.EpisodeState_EPISODE_STATE_COMPLETE}, nil
}

func (s *heldIngest) next(t *testing.T) heldUpload {
	t.Helper()
	select {
	case p := <-s.starts:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("no upload started")
		return heldUpload{}
	}
}

func heldWorker(t *testing.T, ids ...string) (*DataTransferWorker, *heldIngest, string) {
	t.Helper()
	mgr, root := newTestManager(t)
	for _, id := range ids {
		writeFixtureEpisode(t, root, id, "rolling", "pending", map[string][]byte{"events.jsonl": []byte(id)})
	}
	s := &heldIngest{starts: make(chan heldUpload, 16)}
	w := newTestWorker(mgr, startFakeIngest2(t, s))
	w.SetIngestEndpoint("wendy")
	return w, s, root
}

func runHeldPass(ctx context.Context, w *DataTransferWorker) <-chan error {
	result := make(chan error, 1)
	go func() { result <- w.runPass(ctx) }()
	return result
}

func TestHostedUploadPrioritizesNewRecordingsAndDrainsOldest(t *testing.T) {
	w, server, root := heldWorker(t, "a", "b", "c", "d", "e", "f")
	tick := make(chan time.Time, 1)
	w.newTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	var dials, closes atomic.Int32
	factory := w.factory
	w.factory = func(ctx context.Context, dest ingestDestination) (cloudpb.DataIngestServiceClient, func(), error) {
		dials.Add(1)
		client, closeFn, err := factory(ctx, dest)
		return client, func() { closes.Add(1); closeFn() }, err
	}
	pass := runHeldPass(t.Context(), w)
	held := map[string]chan error{}
	for range 3 {
		p := server.next(t)
		held[p.id] = p.release
	}
	if held["a"] == nil || held["b"] == nil || held["f"] == nil {
		t.Fatalf("started %v, want the two oldest and the newest", held)
	}
	// A full refresh sees the other in-flight IDs, a new eligible recording
	// and several ineligible ones. It must not resend or reroute any of them.
	writeCampaign(t, root, "private", "manual", "")
	deployUploadCampaign(t, w.manager, "other", "always", "different.example")
	for _, id := range []string{"rolling", "private", "other", "later"} {
		writeFixtureEpisode(t, root, id, id, "pending", map[string][]byte{"events.jsonl": []byte(id)})
	}
	if _, err := w.manager.UpdateUploadState("later", func(s *data.WorkflowState) {
		s.NextAttemptUnixNanos = time.Now().Add(time.Hour).UnixNano()
	}); err != nil {
		t.Fatal(err)
	}
	tick <- time.Now()
	held["f"] <- nil
	fresh := server.next(t)
	if fresh.id != "rolling" {
		t.Fatalf("latest slot sent %s", fresh.id)
	}
	held["a"] <- nil
	c := server.next(t)
	if c.id != "c" {
		t.Fatalf("backlog sent %s", c.id)
	}
	held["b"] <- nil
	d := server.next(t)
	if d.id != "d" {
		t.Fatalf("backlog sent %s", d.id)
	}
	for _, p := range []heldUpload{fresh, c, d} {
		p.release <- nil
	}
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	if server.peak.Load() != 3 || dials.Load() != 1 || closes.Load() != 1 || len(server.starts) != 0 {
		t.Fatalf("peak %d, dials %d, closes %d, unexpected starts %d", server.peak.Load(), dials.Load(), closes.Load(), len(server.starts))
	}
	for _, id := range []string{"a", "b", "c", "d", "f", "rolling"} {
		if got := uploadState(t, w.manager, id).State; got != uploadStateUploaded {
			t.Errorf("%s: %s", id, got)
		}
	}
	for _, id := range []string{"e", "private", "other", "later"} {
		if got := uploadState(t, w.manager, id).State; got != uploadStatePending {
			t.Errorf("%s: %s", id, got)
		}
	}
}

func TestHostedUploadKeepsCappedAndCustomRoutesSerial(t *testing.T) {
	for _, dest := range []string{"wendy", "other.example"} {
		t.Run(dest, func(t *testing.T) {
			w, s, root := heldWorker(t, "a", "b", "c")
			w.SetIngestEndpoint(dest)
			if dest == "wendy" {
				writeCampaign(t, root, "rolling", "always", "262144")
			}
			pass := runHeldPass(t.Context(), w)
			for _, id := range []string{"a", "b", "c"} {
				p := s.next(t)
				if p.id != id {
					t.Fatalf("started %s, want %s", p.id, id)
				}
				p.release <- nil
			}
			if err := <-pass; err != nil {
				t.Fatal(err)
			}
			if s.peak.Load() != 1 {
				t.Errorf("peak %d, want one stream", s.peak.Load())
			}
		})
	}
}

func TestHostedUploadRouteFailureDrainsInFlightAndPreservesBacklog(t *testing.T) {
	w, s, _ := heldWorker(t, "a", "b", "c", "d", "e")
	pass := runHeldPass(t.Context(), w)
	failed, one, two := s.next(t), s.next(t), s.next(t)
	failed.release <- status.Error(codes.Unavailable, "gateway unavailable")
	waitForCampaignState(t, "failed upload restored", func() bool {
		state := uploadState(t, w.manager, failed.id)
		return state.State == uploadStatePending && state.LastError != ""
	})
	one.release <- nil
	two.release <- nil
	if err := <-pass; transportStalled(err) == nil {
		t.Fatalf("unexpected error %v", err)
	}
	if len(s.starts) != 0 {
		t.Fatal("started more work on a failed route")
	}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		want := uploadStatePending
		if id == one.id || id == two.id {
			want = uploadStateUploaded
		}
		if got := uploadState(t, w.manager, id); got.State != want || got.Attempts != 0 {
			t.Errorf("%s: %+v", id, got)
		}
	}
}

func TestHostedUploadStallLeavesEpisodeForRetry(t *testing.T) {
	w, s, _ := heldWorker(t, "a")
	client, closeFn, err := w.factory(t.Context(), ingestDestination{wendyCloud: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	mf, _, err := w.manager.Inspect("a", false)
	if err != nil {
		t.Fatal(err)
	}
	err = w.processEpisode(t.Context(), client, mf, 250*time.Millisecond)
	if len(s.starts) != 1 || transportStalled(err) == nil {
		t.Fatalf("expected stalled ACK, got %v", err)
	}
	if got := uploadState(t, w.manager, "a"); got.State != uploadStatePending || got.Attempts != 0 || got.LastError == "" {
		t.Fatalf("stalled upload lost its place: %+v", got)
	}
}

func TestHostedUploadYieldsToOtherDestinations(t *testing.T) {
	mgr, root := newTestManager(t)
	deployUploadCampaign(t, mgr, "hosted", "always", "wendy")
	deployUploadCampaign(t, mgr, "explicit", "always", "other.example")
	files := map[string][]byte{"events.jsonl": []byte("event")}
	for i := range maxRouteUploads + 4 {
		writeFixtureEpisode(t, root, fmt.Sprintf("ep-%02d", i), "hosted", "pending", files)
	}
	writeFixtureEpisode(t, root, "other", "explicit", "pending", files)
	s := newFakeIngestServer()
	s.beginState = cloudpb.EpisodeState_EPISODE_STATE_COMPLETE
	w := newTestWorker(mgr, startFakeIngest(t, s))
	if err := w.runPass(t.Context()); err != nil {
		t.Fatal(err)
	}
	remaining, err := mgr.EpisodesAwaitingUpload()
	if err != nil || len(remaining) != 4 || uploadState(t, mgr, "other").State != uploadStateUploaded {
		t.Fatalf("remaining %d, error %v, other destination %s", len(remaining), err, uploadState(t, mgr, "other").State)
	}
	if err := w.runPass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if remaining, err := mgr.EpisodesAwaitingUpload(); err != nil || len(remaining) != 0 {
		t.Fatalf("backlog left after second pass: %d, %v", len(remaining), err)
	}
}

type reportingIngest struct {
	heldIngest
	advance bool
}

func (s *reportingIngest) UploadEpisodeChunk(stream grpc.BidiStreamingServer[cloudpb.EpisodeChunk, cloudpb.EpisodeChunkAck]) error {
	chunk, err := stream.Recv()
	if err != nil {
		return err
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for i := range len(chunk.GetData()) {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-tick.C:
		}
		offset := uint64(1)
		if s.advance {
			offset = uint64(i + 1)
		}
		if err := stream.Send(&cloudpb.EpisodeChunkAck{EpisodeId: chunk.GetEpisodeId(), Path: chunk.GetPath(), ReceivedOffset: offset}); err != nil {
			return err
		}
	}
	return nil
}

func TestHostedUploadOnlyAdvancingACKsResetTimeout(t *testing.T) {
	for _, advance := range []bool{false, true} {
		t.Run(fmt.Sprintf("advance=%v", advance), func(t *testing.T) {
			mgr, root := newTestManager(t)
			writeFixtureEpisode(t, root, "ep-progress", "", "pending", map[string][]byte{"events.jsonl": make([]byte, 24)})
			server := &reportingIngest{advance: advance}
			client := startFakeIngest2(t, server)
			w := newTestWorker(mgr, client)
			mf, _, err := mgr.Inspect("ep-progress", false)
			if err != nil {
				t.Fatal(err)
			}
			err = w.processEpisode(t.Context(), client, mf, 250*time.Millisecond)
			got := uploadState(t, mgr, mf.ID)
			if advance {
				if err != nil || got.State != uploadStateUploaded {
					t.Fatalf("healthy progress timed out: %+v, %v", got, err)
				}
			} else if transportStalled(err) == nil || got.State != uploadStatePending || got.Attempts != 0 {
				t.Fatalf("duplicate ACKs were treated as progress: %+v, %v", got, err)
			}
		})
	}
}
