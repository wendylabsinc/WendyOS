package services

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testRecoveryAU(key bool) []byte {
	if key {
		return []byte{0, 0, 1, 7, 0x42, 0, 0, 1, 8, 0x80, 0, 0, 1, 0x65, 0xb8, 0xaa}
	}
	return []byte{0, 0, 1, 0x41, 0xc0, 0xbb}
}

// next collects the output of one read for byte-stream comparisons in tests.
func (v *h264Viewer) next(frame *videoFrame) []byte {
	var out []byte
	err := v.forward(frame, func(data []byte) error {
		out = append(out, data...)
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}

func TestH264LossMarkerFollowsQueuedPrefix(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	slowID, slow, _ := h.subscribe()
	defer h.unsubscribe(slowID)
	fastID, fast, _ := h.subscribe()
	defer h.unsubscribe(fastID)
	for i := 0; i < 5; i++ {
		original := &videoFrame{data: testRecoveryAU(i == 0), codec: agentpb.VideoCodec_VIDEO_CODEC_H264}
		h.broadcast(original)
		if f := <-fast; f.h264Discontinuity {
			t.Fatal("fast viewer marked as damaged")
		}
		if original.h264Discontinuity {
			t.Fatal("shared frame was mutated")
		}
	}
	for len(slow) > 0 {
		if f := <-slow; f.h264Discontinuity {
			t.Fatal("loss attributed to queued prefix")
		}
	}
	original := &videoFrame{data: testRecoveryAU(false), codec: agentpb.VideoCodec_VIDEO_CODEC_H264}
	h.broadcast(original)
	if f := <-slow; !f.h264Discontinuity {
		t.Fatal("first post-loss chunk lacks marker")
	}
	if f := <-fast; f.h264Discontinuity {
		t.Fatal("fast viewer marked as damaged")
	}
	if original.h264Discontinuity {
		t.Fatal("shared frame mutated after overflow")
	}
	h.broadcast(original)
	if f := <-slow; f.h264Discontinuity {
		t.Fatal("marker repeated without another loss")
	}
}

// Exercise the real subscriber queue and gRPC pump. Every post-loss IDR is
// larger than a wire message, so waiting for a smaller one would stall forever.
func TestH264PumpRecoversWhenEveryKeyframeExceedsWireLimit(t *testing.T) {
	h, stop := newTestHub(t)
	defer stop()
	id, ch, err := h.subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(id)
	publish := func(data []byte) {
		h.broadcast(&videoFrame{data: data, codec: agentpb.VideoCodec_VIDEO_CODEC_H264})
	}
	dependent := testRecoveryAU(false)
	for i := 0; i <= cap(ch); i++ {
		publish(dependent)
	}
	if h.drops(id) != 1 {
		t.Fatalf("got %d drops, want 1", h.drops(id))
	}
	var history []*videoFrame
	for len(ch) > 0 {
		history = append(history, <-ch)
	}
	want := bytes.Repeat(dependent, len(history))
	publish(dependent) // still depends on the dropped picture
	history = append(history, <-ch)
	for _, size := range []int{2*maxFrameBytes + 33, maxFrameBytes + 1} {
		key := bytes.Repeat([]byte{0xaa}, size)
		copy(key, testRecoveryAU(true))
		want = append(want, key...)
		for len(key) > 0 {
			n := min(256<<10, len(key))
			publish(key[:n])
			history = append(history, <-ch)
			key = key[n:]
		}
	}
	for _, part := range [][]byte{dependent[:2], dependent[2:4], dependent[4:]} {
		publish(part)
		history = append(history, <-ch)
	}
	want = append(want, dependent...)
	queued := make(chan *videoFrame, len(history))
	for _, f := range history {
		queued <- f
	}
	close(queued)
	stream := newFakeVideoStream(context.Background())
	err = (&VideoService{}).pumpFrames(stream, h, id, queued)
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "video producer stopped unexpectedly") {
		t.Fatalf("unexpected stream exit: %v", err)
	}
	for _, data := range stream.frames {
		if len(data) > maxFrameBytes {
			t.Fatalf("oversized message of %d bytes", len(data))
		}
	}
	if got := bytes.Join(stream.frames, nil); !bytes.Equal(got, want) {
		t.Fatalf("after one drop got %d bytes, want %d from first intact IDR onward plus queued prefix (%v)", len(got), len(want), err)
	}
}

// A byte-stream read is only a fragment. A single high-detail 4K picture can
// span many reads and exceed the recovery buffer without any queue loss.
func TestH264LargeFragmentedPicture(t *testing.T) {
	var fast, slow h264Viewer
	key := testRecoveryAU(true)
	large := append(bytes.Clone(key), bytes.Repeat([]byte{0xaa}, 2*maxFrameBytes)...)
	// The slow viewer missed a chunk just before this keyframe. It must wait
	// for the whole picture while the healthy viewer receives every byte.
	const chunkSize = 256 << 10
	for off := 0; off < len(large); off += chunkSize {
		chunk := large[off:min(off+chunkSize, len(large))]
		if got := fast.next(&videoFrame{data: chunk}); !bytes.Equal(got, chunk) {
			t.Fatalf("healthy viewer at offset %d: got %d bytes, want %d unchanged", off, len(got), len(chunk))
		}
		if got := slow.next(&videoFrame{data: chunk, h264Discontinuity: off == 0}); len(got) != 0 {
			t.Fatalf("recovering viewer received %d bytes from oversized IDR", len(got))
		}
	}
	continuation := []byte{0, 0, 1, 0x65, 0x4c, 0xaa} // first_mb_in_slice=1
	dependent := testRecoveryAU(false)
	for _, chunk := range [][]byte{continuation, dependent[:2], dependent[2:4]} {
		if got := fast.next(&videoFrame{data: chunk}); !bytes.Equal(got, chunk) {
			t.Fatal("healthy stream changed after oversized picture")
		}
		if got := slow.next(&videoFrame{data: chunk}); len(got) != 0 {
			t.Fatal("resumed before the next complete IDR")
		}
	}
	got := slow.next(&videoFrame{data: dependent[4:]})
	if !bytes.Equal(got, bytes.Join([][]byte{large, continuation, dependent}, nil)) {
		t.Fatal("did not resume with the complete multi-slice IDR and following bytes")
	}
	// This encoder sent its parameter sets only at the start of the large IDR.
	bareIDR := []byte{0, 0, 1, 0x65, 0xb8, 0xcc}
	if got = slow.next(&videoFrame{data: bareIDR, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("resumed before the next bare IDR was complete")
	}
	got = slow.next(&videoFrame{data: dependent})
	if !h264RecoveryPoint(got) || !bytes.HasSuffix(got, append(bytes.Clone(bareIDR), dependent...)) {
		t.Fatal("did not resume at the next complete IDR with the original decoder settings")
	}
}

// Exercise the real four-slot hub repeatedly, while the other viewer keeps
// up. Both consume one continuous connection's payloads; neither reconnects.
func TestH264ViewerRecoversWithRealDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	launch := gstreamerForSendOnceTest(ctx, t)
	encoded := encodeSendOnceH264(ctx, t, launch)
	for _, mode := range []struct {
		name  string
		parts int
		noAUD bool
	}{
		{"whole_access_units", 1, false}, {"split_start_codes_and_pictures", 4, false},
		{"split_without_access_unit_delimiters", 4, true},
	} {
		parts := mode.parts
		t.Run(mode.name, func(t *testing.T) {
			source := encoded
			if mode.noAUD {
				source = make([][]byte, len(encoded))
				for i, au := range encoded {
					start, header, ok := h264NextNAL(au, 0)
					for ok {
						next, nh, more := h264NextNAL(au, header+1)
						end := len(au)
						if more {
							end = next
						}
						if au[header]&0x1f != h264NALAUD {
							source[i] = append(source[i], au[start:end]...)
						}
						start, header, ok = next, nh, more
					}
				}
			}
			reference, diagnostics, err := decodeH264(ctx, launch, bytes.Join(source, nil))
			if err != nil || len(reference) != len(encoded) {
				t.Fatalf("reference: %v %s", err, diagnostics)
			}
			h, stop := newTestHub(t)
			defer stop()
			slowID, slowCh, _ := h.subscribe()
			defer h.unsubscribe(slowID)
			fastID, fastCh, _ := h.subscribe()
			defer h.unsubscribe(fastID)
			var slow, fast h264Viewer
			var slowBytes, fastBytes []byte
			var chunks [][]byte
			for _, au := range source {
				if parts == 1 {
					chunks = append(chunks, au)
				} else {
					chunks = append(chunks, au[:2], au[2:5], au[5:len(au)/2], au[len(au)/2:])
				}
			}
			drop1, drop2 := 20*parts+4, 50*parts+4
			for i, chunk := range chunks {
				h.broadcast(&videoFrame{data: chunk, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, auAligned: parts == 1})
				fastBytes = append(fastBytes, fast.next(<-fastCh)...)
				hold := (i >= drop1-4 && i < drop1) || (i >= drop2-4 && i < drop2)
				if !hold {
					for len(slowCh) > 0 {
						slowBytes = append(slowBytes, slow.next(<-slowCh)...)
					}
				}
			}
			if h.subscriberErr(slowID) != nil || h.drops(slowID) != 2 {
				t.Fatalf("stream ended or unexpected loss count: %v %d", h.subscriberErr(slowID), h.drops(slowID))
			}
			end1, end2 := 24, 54
			if parts == 4 {
				end1, end2 = 21, 51
			}
			var wanted [][]byte
			wanted = append(wanted, reference[:end1]...)
			wanted = append(wanted, reference[30:end2]...)
			wanted = append(wanted, reference[60:]...)
			requireH264Decodes(ctx, t, launch, "recovering viewer", slowBytes, wanted)
			requireH264Decodes(ctx, t, launch, "unaffected fast viewer", fastBytes, reference)
		})
	}
}

func TestH264RecoveryWaitsForWholeFirstIDRSlice(t *testing.T) {
	var v h264Viewer
	key := testRecoveryAU(true)
	v.next(&videoFrame{data: key, auAligned: true})   // remember the decoder settings
	continuation := []byte{0, 0, 1, 0x65, 0x4c, 0xaa} // first_mb_in_slice=1
	if got := v.next(&videoFrame{data: continuation, auAligned: true, h264Discontinuity: true}); len(got) != 0 {
		t.Fatal("resumed on continuation slice")
	}
	// Split the IDR across reads and across a second slice of the same picture.
	first := []byte{0, 0, 1, 0x65, 0xb8, 0xcc}
	if got := v.next(&videoFrame{data: first}); len(got) != 0 {
		t.Fatal("resumed before IDR was complete")
	}
	if got := v.next(&videoFrame{data: continuation}); len(got) != 0 {
		t.Fatal("second slice incorrectly ended the IDR")
	}
	got := v.next(&videoFrame{data: testRecoveryAU(false)})
	if !h264RecoveryPoint(got) || !bytes.Contains(got, append(bytes.Clone(first), continuation...)) {
		t.Fatalf("lost slices/settings: %x", got)
	}
}

func TestH264RecoveryDiscardsInterruptedKeyframe(t *testing.T) {
	var v h264Viewer
	key := testRecoveryAU(true)
	v.next(&videoFrame{data: key, auAligned: true})
	v.next(&videoFrame{data: key[:len(key)-1], h264Discontinuity: true})
	if got := v.next(&videoFrame{data: []byte{0xaa}, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("continued a damaged IDR")
	}
	if got := v.next(&videoFrame{data: testRecoveryAU(false)}); len(got) > 0 {
		t.Fatal("resumed on a dependent frame")
	}
	v.next(&videoFrame{data: key})
	if got := v.next(&videoFrame{data: testRecoveryAU(false)}); !h264RecoveryPoint(got) {
		t.Fatal("did not recover at the next intact IDR")
	}
}

func TestH264InterruptedLargeIDRKeepsOnlyDelimitedSettings(t *testing.T) {
	var v h264Viewer
	padding := bytes.Repeat([]byte{0xaa}, maxFrameBytes)
	if got := v.next(&videoFrame{data: append(testRecoveryAU(true), 0xaa), h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("sent partial IDR")
	}
	if got := v.next(&videoFrame{data: padding}); len(got) > 0 {
		t.Fatal("resumed at the message boundary")
	}
	continuation := []byte{0, 0, 1, 0x65, 0x4c, 0xaa}
	if got := v.next(&videoFrame{data: continuation, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("sent an interrupted IDR")
	}
	aud := []byte{0, 0, 1, 9, 0xf0}
	sei := []byte{0, 0, 1, 6, 0x80}
	bare := []byte{0, 0, 1, 0x65, 0xb8, 0xcc}
	if got := v.next(&videoFrame{data: bytes.Join([][]byte{aud, sei, bare}, nil)}); len(got) > 0 {
		t.Fatal("resumed before the next IDR was complete")
	}
	if got := v.next(&videoFrame{data: padding}); len(got) > 0 {
		t.Fatal("sent an unfinished bare IDR")
	}
	follow := testRecoveryAU(false)
	sets := []byte{0, 0, 0, 1, 7, 0x42, 0, 0, 0, 1, 8, 0x80}
	want := bytes.Join([][]byte{aud, sets, sei, bare, padding, follow}, nil)
	if got := v.next(&videoFrame{data: follow}); !bytes.Equal(got, want) {
		t.Fatal("did not insert cached settings between AUD and SEI on a large IDR")
	}

	var incomplete h264Viewer
	incomplete.next(&videoFrame{data: testRecoveryAU(true)[:10], h264Discontinuity: true}) // no delimiter after PPS
	if got := incomplete.next(&videoFrame{data: append(bare, follow...), h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("used a PPS interrupted by the second loss")
	}
}

func TestH264RecoveryWithSplitStartBeforeFullRead(t *testing.T) {
	var v h264Viewer
	first := append(testRecoveryAU(true), 0, 0, 0, 1, 0x41)
	if got := v.next(&videoFrame{data: first, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("resumed without first_mb_in_slice")
	}
	full := bytes.Repeat([]byte{0xbb}, maxFrameBytes)
	if got := v.next(&videoFrame{data: full}); !bytes.Equal(got, append(first, full...)) {
		t.Fatal("lost the split start or bytes of the full read")
	}
	if got := v.next(&videoFrame{data: []byte{0xcc}}); !bytes.Equal(got, []byte{0xcc}) {
		t.Fatal("lost bytes when returning to the healthy parser limit")
	}
}

func TestH264RecoverySafetyBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  bool
		size int
	}{
		{"at_limit", true, maxH264RecoveryBytes},
		{"oversized_IDR", true, maxH264RecoveryBytes + 1},
		{"oversized_dependent", false, maxH264RecoveryBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v h264Viewer
			sent := 0
			send := func(data []byte) error { sent += len(data); return nil }
			start := testRecoveryAU(tc.key)
			if err := v.forward(&videoFrame{data: start, h264Discontinuity: true}, send); err != nil {
				t.Fatal(err)
			}
			block := bytes.Repeat([]byte{0xaa}, 256<<10)
			for left := tc.size - len(start); left > 0; left -= len(block) {
				if err := v.forward(&videoFrame{data: block[:min(left, len(block))]}, send); err != nil {
					t.Fatal(err)
				}
			}
			if sent != 0 || cap(v.units.Pending()) > maxH264RecoveryBytes+6 {
				t.Fatalf("premature send or unbounded buffer: sent=%d cap=%d", sent, cap(v.units.Pending()))
			}
			follow := testRecoveryAU(false)
			want := tc.size + len(follow)
			if !tc.key {
				follow = append(testRecoveryAU(true), follow...)
				want = len(follow)
			}
			err := v.forward(&videoFrame{data: follow}, send)
			if tc.key && tc.size > maxH264RecoveryBytes {
				if status.Code(err) != codes.ResourceExhausted || sent > 0 {
					t.Fatalf("oversized recovery: sent=%d err=%v", sent, err)
				}
			} else if err != nil || sent != want {
				t.Fatalf("sent=%d want=%d err=%v", sent, want, err)
			}
			if cap(v.units.Pending()) > maxFrameBytes {
				t.Fatal("retained a large recovery allocation")
			}
		})
	}
}

type recoveryVideoStream struct {
	*fakeVideoStream
	started chan struct{}
	release chan struct{}
	sent    chan uint64
}

func (s *recoveryVideoStream) Send(f *agentpb.VideoFrame) error {
	if len(s.frames) == 0 {
		close(s.started)
		select {
		case <-s.release:
		case <-s.Context().Done():
			return s.Context().Err()
		}
	}
	if err := s.fakeVideoStream.Send(f); err != nil {
		return err
	}
	s.sent <- f.TimestampNs
	return nil
}

func TestH264PumpRecoversOnSameStreamAfterBlockedSend(t *testing.T) {
	h, stop := newTestHub(t)
	defer stop()
	id, ch, _ := h.subscribe()
	defer h.unsubscribe(id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream := &recoveryVideoStream{fakeVideoStream: newFakeVideoStream(ctx), started: make(chan struct{}), release: make(chan struct{}), sent: make(chan uint64, 16)}
	done := make(chan error, 1)
	go func() { done <- (&VideoService{}).pumpFrames(stream, h, id, ch) }()
	publish := func(i uint64, key bool) {
		h.broadcast(&videoFrame{data: testRecoveryAU(key), tsNs: i, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, auAligned: true})
	}
	receive := func(want uint64) {
		t.Helper()
		select {
		case n := <-stream.sent:
			if n != want {
				t.Fatalf("got frame %d, want %d", n, want)
			}
		case <-ctx.Done():
			t.Fatal("stream did not resume")
		case err := <-done:
			t.Fatalf("stream exited: %v", err)
		}
	}
	publish(0, true)
	select {
	case <-stream.started:
	case <-ctx.Done():
		t.Fatal("stream did not start")
	}
	for i := uint64(1); i <= 5; i++ {
		publish(i, false)
	}
	close(stream.release)
	for i := uint64(0); i <= 4; i++ {
		receive(i)
	}
	publish(6, false)
	publish(7, true)
	receive(7)
	publish(8, false)
	receive(8)
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
}

func TestRawViewerOverflowStillDropsAndContinues(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	id, ch, _ := h.subscribeAsKind("", rawFrames, noPreset)
	defer h.unsubscribe(id)
	for i := 0; i <= cap(ch); i++ {
		h.broadcast(&videoFrame{data: []byte{byte(i)}, codec: agentpb.VideoCodec_VIDEO_CODEC_RAW})
	}
	for len(ch) > 0 {
		<-ch
	}
	h.broadcast(&videoFrame{data: []byte{99}, codec: agentpb.VideoCodec_VIDEO_CODEC_RAW})
	if f := <-ch; !bytes.Equal(f.data, []byte{99}) || h.subscriberErr(id) != nil {
		t.Fatal("raw stream did not continue")
	}
}

func TestH264RecoveryWaitsForDecoderSettings(t *testing.T) {
	var v h264Viewer
	bareIDR := []byte{0, 0, 1, 0x65, 0xb8, 0xaa}
	if got := v.next(&videoFrame{data: bareIDR, auAligned: true, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("recovered without SPS/PPS")
	}
	if got := v.next(&videoFrame{data: testRecoveryAU(true), auAligned: true}); !h264RecoveryPoint(got) {
		t.Fatal("did not resume with decoder settings")
	}
}

func TestH264RecoveryBoundsWireMessages(t *testing.T) {
	h, stop := newTestHub(t)
	defer stop()
	id, ch, _ := h.subscribe()
	defer h.unsubscribe(id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream := newFakeVideoStream(ctx)
	// A keyframe started in one read can complete beside nearly a full read of
	// the next picture. The resumed payload can therefore exceed one message.
	key := append(testRecoveryAU(true), bytes.Repeat([]byte{0xaa}, maxFrameBytes-64)...)
	next := append(testRecoveryAU(false), bytes.Repeat([]byte{0xbb}, maxFrameBytes-64)...)
	ch <- &videoFrame{data: key, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, h264Discontinuity: true}
	ch <- &videoFrame{data: next, codec: agentpb.VideoCodec_VIDEO_CODEC_H264}
	h.mu.Lock()
	h.subs[id].closed = true
	close(ch)
	h.mu.Unlock()
	_ = (&VideoService{}).pumpFrames(stream, h, id, ch)
	if len(stream.frames) != 2 {
		t.Fatalf("messages=%d, want 2", len(stream.frames))
	}
	for _, data := range stream.frames {
		if len(data) > maxFrameBytes {
			t.Fatal("oversized wire message")
		}
	}
	if !bytes.Equal(bytes.Join(stream.frames, nil), append(bytes.Clone(key), next...)) {
		t.Fatal("resumed data changed during message splitting")
	}
}
