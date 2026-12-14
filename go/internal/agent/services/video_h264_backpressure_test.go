package services

import (
	"bytes"
	"context"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Feed both viewers synchronously: the fast viewer keeps up, while the slow
// viewer fills its four-slot queue. After the overflow, let it drain and keep
// producing. It must never receive bytes from beyond the missing chunk.
func overflowH264Viewer(t *testing.T, chunks [][]byte) (slow, fast [][]byte) {
	t.Helper()
	h, cancel := newTestHub(t)
	defer cancel()
	slowID, slowCh, err := h.subscribeSized("", encodedFrames, noPreset, noSize, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(slowID)
	fastID, fastCh, err := h.subscribeSized("", encodedFrames, noPreset, noSize, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(fastID)
	for i, data := range chunks {
		h.broadcast(&videoFrame{data: data, codec: agentpb.VideoCodec_VIDEO_CODEC_H264})
		select {
		case f, ok := <-fastCh:
			if !ok {
				t.Fatal("fast viewer was closed")
			}
			fast = append(fast, f.data)
		default:
			t.Fatal("fast viewer lost a chunk")
		}
		if i == cap(slowCh) {
			for len(slowCh) > 0 {
				slow = append(slow, (<-slowCh).data)
			}
		}
	}
	// A pump must drain any valid prefix and return the subscriber's explicit
	// error, rather than a generic producer error or an indefinite wait.
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	stream := newFakeVideoStream(ctx)
	err = (&VideoService{}).pumpFrames(stream, h, slowID, slowCh)
	slow = append(slow, stream.frames...)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("slow viewer error = %v, want ResourceExhausted", err)
	}
	if h.ctx.Err() != nil || h.subscriberErr(fastID) != nil {
		t.Fatal("one slow viewer interrupted the shared producer or fast viewer")
	}
	if h.drops(slowID) != 1 || h.drops(fastID) != 0 {
		t.Fatalf("drops: slow=%d fast=%d", h.drops(slowID), h.drops(fastID))
	}
	return slow, fast
}

func TestH264ViewerOverflowEndsBeforeMissingData(t *testing.T) {
	// Deliberately split Annex B start codes: producer reads are byte chunks,
	// not necessarily complete pictures or even complete NAL units.
	chunks := [][]byte{{0, 0}, {0, 1, 0x67}, {0, 0, 1, 0x68}, {0, 0, 1, 0x65, 1}, {2, 3}, {4, 5}, {0, 0, 1, 0x41, 6}}
	slow, fast := overflowH264Viewer(t, chunks)
	if !bytes.Equal(bytes.Join(slow, nil), bytes.Join(chunks[:4], nil)) {
		t.Fatal("slow viewer received data beyond the first missing chunk")
	}
	if !bytes.Equal(bytes.Join(fast, nil), bytes.Join(chunks, nil)) {
		t.Fatal("fast viewer did not receive the complete stream")
	}
}

func TestH264ViewerOverflowRealDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	launch := gstreamerForSendOnceTest(ctx, t)
	chunks := encodeSendOnceH264(ctx, t, launch)
	reference, diagnostics, err := decodeH264(ctx, launch, bytes.Join(chunks, nil))
	if err != nil || len(reference) != len(chunks) {
		t.Fatalf("reference decode: %v, %d pictures: %s", err, len(reference), diagnostics)
	}
	slow, fast := overflowH264Viewer(t, chunks)
	requireH264Decodes(ctx, t, launch, "slow viewer's contiguous prefix", bytes.Join(slow, nil), reference[:4])
	requireH264Decodes(ctx, t, launch, "unaffected fast viewer", bytes.Join(fast, nil), reference)
}

func TestRawViewerOverflowStillDropsAndContinues(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	id, ch, err := h.subscribeSized("", rawFrames, noPreset, noSize, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(id)
	for i := 0; i <= cap(ch); i++ {
		h.broadcast(&videoFrame{data: []byte{byte(i)}, codec: agentpb.VideoCodec_VIDEO_CODEC_RAW})
	}
	for len(ch) > 0 {
		<-ch
	}
	h.broadcast(&videoFrame{data: []byte{99}, codec: agentpb.VideoCodec_VIDEO_CODEC_RAW})
	select {
	case f, ok := <-ch:
		if !ok || !bytes.Equal(f.data, []byte{99}) {
			t.Fatal("raw viewer did not resume")
		}
	default:
		t.Fatal("raw viewer received no frame")
	}
	if h.subscriberErr(id) != nil {
		t.Fatal(h.subscriberErr(id))
	}
}

type blockedH264Viewer struct {
	*fakeVideoStream
	started chan struct{}
	release chan struct{}
}

func (s *blockedH264Viewer) Send(frame *agentpb.VideoFrame) error {
	if len(s.frames) == 0 {
		close(s.started)
		select {
		case <-s.release:
		case <-s.Context().Done():
			return s.Context().Err()
		}
	}
	return s.fakeVideoStream.Send(frame)
}

func TestH264ViewerOverflowWhileSendBlocked(t *testing.T) {
	for _, cancelSend := range []bool{false, true} {
		name := "resume"
		if cancelSend {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			h, cancelHub := newTestHub(t)
			defer cancelHub()
			id, ch, err := h.subscribeSized("", encodedFrames, noPreset, noSize, true)
			if err != nil {
				t.Fatal(err)
			}
			defer h.unsubscribe(id)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			stream := &blockedH264Viewer{fakeVideoStream: newFakeVideoStream(ctx), started: make(chan struct{}), release: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- (&VideoService{}).pumpFrames(stream, h, id, ch) }()
			publish := func(i byte) { h.broadcast(&videoFrame{data: []byte{i}, codec: agentpb.VideoCodec_VIDEO_CODEC_H264}) }
			publish(0)
			select {
			case <-stream.started:
			case <-ctx.Done():
				t.Fatal("pump never started")
			}
			for i := byte(1); i <= 6; i++ {
				publish(i)
			}
			if cancelSend {
				cancel()
			} else {
				close(stream.release)
			}
			select {
			case err := <-done:
				if cancelSend {
					if err != context.Canceled {
						t.Fatalf("cancel: %v", err)
					}
				} else {
					if status.Code(err) != codes.ResourceExhausted {
						t.Fatalf("overflow: %v", err)
					}
					if !bytes.Equal(bytes.Join(stream.frames, nil), []byte{0, 1, 2, 3, 4}) {
						t.Fatalf("received %v", stream.frames)
					}
				}
			case <-time.After(4 * time.Second):
				t.Fatal("pump did not exit")
			}
		})
	}
}

// Parameter-less views must use the same loss policy as views that assert a
// size; explicit capture holds are not a reliable way to identify a viewer.
func TestH264ViewerOverflowPolicyOnHubCreationAndJoin(t *testing.T) {
	for _, req := range []*agentpb.StreamVideoRequest{{}, {Width: 640, Height: 480, Framerate: 30}} {
		svc := newTestVideoService(nil, nil)
		installFakeProducers(svc)
		h, id, _, err := svc.getOrCreateHub(context.Background(), "/dev/video0", req, hubHolderStreamClient)
		if err != nil {
			t.Fatal(err)
		}
		defer h.unsubscribe(id)
		_, joined, _, err := svc.getOrCreateHub(context.Background(), "/dev/video0", req, hubHolderStreamClient)
		if err != nil {
			t.Fatal(err)
		}
		defer h.unsubscribe(joined)
		h.mu.Lock()
		firstPolicy, joinPolicy := h.subs[id].endOnH264Loss, h.subs[joined].endOnH264Loss
		h.mu.Unlock()
		if !firstPolicy || !joinPolicy {
			t.Fatalf("request %v: creation=%v join=%v", req, firstPolicy, joinPolicy)
		}
	}
}
