package services

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testRecoveryAU(key bool) []byte {
	if key {
		return h264Stream(3, h264TestSPS, h264TestPPS0, []byte{0x65, 0xb8, 0xaa})
	}
	return []byte{0, 0, 1, 0x41, 0xc0, 0xbb}
}

func h264RecoveryPoint(au []byte) bool {
	_, ok := h264RandomAccessOffset(au)
	return ok && h264StartsIDR(au)
}

// next collects the output of one read for byte-stream comparisons in tests.
func (v *h264Viewer) next(frame *videoFrame) []byte {
	var out []byte
	err := v.forward(frame, func(data []byte, _ uint64) error {
		out = append(out, data...)
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}

func TestH264LossMarkerFollowsQueuedPrefix(t *testing.T) {
	for name, dropped := range map[string]int{"split_start_code": 2, "whole_slice_header": 6} {
		t.Run(name, func(t *testing.T) {
			h, cancel := newTestHub(t)
			defer cancel()
			slowID, slow, _ := h.subscribe()
			defer h.unsubscribe(slowID)
			fastID, fast, _ := h.subscribe()
			defer h.unsubscribe(fastID)
			var slowViewer, fastViewer h264Viewer
			var slowBytes, fastBytes []byte
			publish := func(data []byte) {
				original := &videoFrame{data: data, codec: agentpb.VideoCodec_VIDEO_CODEC_H264}
				h.broadcast(original)
				f := <-fast
				if original.h264Discontinuity || f.h264Discontinuity || h.dequeueDrops(fastID) != 0 {
					t.Fatal("subscriber loss affected the source or fast viewer")
				}
				fastBytes = append(fastBytes, fastViewer.next(f)...)
			}
			receive := func(want uint64) {
				f := <-slow
				if got := h.dequeueDrops(slowID); got != want || f.h264Discontinuity != (want > 0) {
					t.Fatalf("drops=%d marked=%v, want %d drops immediately before this read", got, f.h264Discontinuity, want)
				}
				slowBytes = append(slowBytes, slowViewer.next(f)...)
			}

			// A complete keyframe fills the queue. The following picture's
			// four-byte start code and slice header arrive one byte at a time.
			key := testRecoveryAU(true)
			next := append([]byte{0}, testRecoveryAU(false)...)
			for _, part := range [][]byte{key[:2], key[2:4], key[4:6], key[6:]} {
				publish(part)
			}
			for i := range dropped {
				publish(next[i : i+1])
			}
			for len(slow) > 0 {
				receive(0)
			}
			wantDrops := uint64(dropped)
			for i := dropped; i < len(next); i++ {
				publish(next[i : i+1])
				receive(wantDrops)
				wantDrops = 0
			}
			publish(key)
			receive(0)
			publish(next)
			receive(0)
			if h.drops(slowID) != uint64(dropped) || h.unreportedDrops(slowID) != 0 || h.drops(fastID) != 0 {
				t.Fatal("subscriber drop accounting changed")
			}
			if !bytes.Equal(slowBytes, bytes.Repeat(key, 2)) || !bytes.Equal(fastBytes, bytes.Join([][]byte{key, next, key}, nil)) {
				t.Fatalf("wrong pictures around the split gap: slow %x, fast %x", slowBytes, fastBytes)
			}
		})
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
	for _, part := range [][]byte{dependent[:2], dependent[2:4], dependent[4:], testRecoveryAU(true)[:5]} {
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
// span many reads and exceed the wire message limit without any queue loss.
func TestH264LargeFragmentedPicture(t *testing.T) {
	var fast, slow h264Viewer
	key := testRecoveryAU(true)
	large := append(bytes.Clone(key), bytes.Repeat([]byte{0xaa}, 2*maxFrameBytes)...)
	// Only the slow viewer missed a chunk before this keyframe. Neither
	// viewer can safely send any part until the picture is complete.
	const chunkSize = 256 << 10
	for off := 0; off < len(large); off += chunkSize {
		chunk := large[off:min(off+chunkSize, len(large))]
		if got := fast.next(&videoFrame{data: chunk}); len(got) != 0 {
			t.Fatalf("healthy viewer at offset %d sent %d bytes of an unfinished IDR", off, len(got))
		}
		if got := slow.next(&videoFrame{data: chunk, h264Discontinuity: off == 0}); len(got) != 0 {
			t.Fatalf("recovering viewer received %d bytes from oversized IDR", len(got))
		}
	}
	continuation := []byte{0, 0, 1, 0x65, 0x4c, 0xaa} // first_mb_in_slice=1
	dependent := testRecoveryAU(false)
	for _, chunk := range [][]byte{continuation, dependent[:2], dependent[2:4]} {
		if got := fast.next(&videoFrame{data: chunk}); len(got) != 0 {
			t.Fatal("healthy viewer sent a picture before the next slice header was complete")
		}
		if got := slow.next(&videoFrame{data: chunk}); len(got) != 0 {
			t.Fatal("resumed before the next complete IDR")
		}
	}
	want := append(large, continuation...)
	for name, viewer := range map[string]*h264Viewer{"healthy": &fast, "recovering": &slow} {
		if got := viewer.next(&videoFrame{data: dependent[4:]}); !bytes.Equal(got, want) {
			t.Fatalf("%s viewer did not send exactly the complete multi-slice IDR", name)
		}
	}
	// This encoder sent its parameter sets only at the start of the large IDR.
	bareIDR := []byte{0, 0, 1, 0x65, 0xb8, 0xcc}
	if got := slow.next(&videoFrame{data: bareIDR, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("resumed before the next bare IDR was complete")
	}
	got := slow.next(&videoFrame{data: dependent})
	if !h264RecoveryPoint(got) || !bytes.HasSuffix(got, bareIDR) {
		t.Fatal("did not resume at the next complete IDR with the original decoder settings")
	}
}

// Hold the slow viewer's four-slot queue full at each chosen read. Replay the
// deliveries through one RPC per viewer so neither reconnects between losses.
func pumpH264WithDrops(t *testing.T, chunks [][]byte, aligned bool, drop1, drop2 int) (slow, fast []byte) {
	t.Helper()
	h, stop := newTestHub(t)
	defer stop()
	slowID, slowCh, _ := h.subscribe()
	defer h.unsubscribe(slowID)
	fastID, fastCh, _ := h.subscribe()
	defer h.unsubscribe(fastID)
	slowReads := make(chan *videoFrame, len(chunks))
	fastReads := make(chan *videoFrame, len(chunks))
	for i, chunk := range chunks {
		h.broadcast(&videoFrame{data: chunk, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, auAligned: aligned})
		fastReads <- <-fastCh
		if (i >= drop1-cap(slowCh) && i < drop1) || (i >= drop2-cap(slowCh) && i < drop2) {
			continue
		}
		for len(slowCh) > 0 {
			slowReads <- <-slowCh
		}
	}
	if h.subscriberErr(slowID) != nil || h.drops(slowID) != 2 || h.drops(fastID) != 0 {
		t.Fatalf("stream error %v, drops slow=%d fast=%d, want 2 and 0", h.subscriberErr(slowID), h.drops(slowID), h.drops(fastID))
	}
	return bytes.Join(pumpClosed(h, slowID, slowReads), nil), bytes.Join(pumpClosed(h, fastID, fastReads), nil)
}

func TestH264PumpNeverSendsAPictureInterruptedByQueueLoss(t *testing.T) {
	first := testRecoveryAU(true)
	rejoin := append(testRecoveryAU(true), 11)
	last := append(testRecoveryAU(true), 12)
	dependent := testRecoveryAU(false)
	chunks := [][]byte{
		first,
		testRecoveryAU(true), {1}, {2}, {3}, {4}, {5}, // read 5 drops byte 4
		dependent,
		// The read that completes the recovery IDR also starts the picture
		// interrupted by the second loss. Its prefix must stay buffered.
		rejoin[:2], append(bytes.Clone(rejoin[2:]), dependent...),
		{6}, {7}, {8}, {9}, {10}, // read 13 drops byte 9
		dependent, last, dependent,
		first[:15], // confirms the last picture, then the producer stops mid-IDR
	}
	slow, fast := pumpH264WithDrops(t, chunks, false, 5, 13)
	if want := bytes.Join([][]byte{first, rejoin, last, dependent}, nil); !bytes.Equal(slow, want) {
		t.Errorf("slow viewer received %x, want only intact pictures %x", slow, want)
	}
	if want := bytes.Join(chunks[:len(chunks)-1], nil); !bytes.Equal(fast, want) {
		t.Errorf("fast viewer received %x, want every complete picture %x", fast, want)
	}
}

func TestH264ViewerRecoversWithRealDecoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	launch := gstreamerForSendOnceTest(ctx, t)
	encoded := encodeSendOnceH264(ctx, t, launch)
	for _, mode := range []struct {
		name                string
		parts               int
		noAUD               bool
		first, second, part int
	}{
		{"whole_access_units", 1, false, 24, 54, 0},
		{"split_start_codes_and_pictures", 4, false, 21, 51, 0},
		{"split_without_access_unit_delimiters", 4, true, 21, 51, 0},
		{"middle_of_IDR_then_dependent_picture", 4, false, 15, 50, 3},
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
			var chunks [][]byte
			for _, au := range source {
				if parts == 1 {
					chunks = append(chunks, au)
				} else {
					chunks = append(chunks, au[:2], au[2:5], au[5:len(au)/2], au[len(au)/2:])
				}
			}
			if parts > 1 {
				chunks = append(chunks, source[0][:6]) // delimit the final picture
			}
			slowBytes, fastBytes := pumpH264WithDrops(t, chunks, parts == 1, mode.first*parts+mode.part, mode.second*parts+mode.part)
			var wanted [][]byte
			wanted = append(wanted, reference[:mode.first]...)
			wanted = append(wanted, reference[30:mode.second]...)
			wanted = append(wanted, reference[60:]...)
			requireH264Decodes(ctx, t, launch, "recovering viewer", slowBytes, wanted)
			requireH264Decodes(ctx, t, launch, "unaffected fast viewer", fastBytes, reference)
		})
	}
}

func TestH264LateViewerSkipsOrphanedSlice(t *testing.T) {
	var v h264Viewer
	continuation := []byte{0, 0, 1, 0x65, 0x4c, 0xaa} // first_mb_in_slice=1
	key := testRecoveryAU(true)
	var got []byte
	for _, read := range [][]byte{continuation, key, testRecoveryAU(false)} {
		got = append(got, v.next(&videoFrame{data: read})...)
	}
	if !bytes.Equal(got, key) {
		t.Fatalf("late viewer got %x, want only the complete IDR %x", got, key)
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
	sets := h264Stream(4, h264TestSPS, h264TestPPS0)
	want := bytes.Join([][]byte{aud, sets, sei, bare, padding}, nil)
	if got := v.next(&videoFrame{data: follow}); !bytes.Equal(got, want) {
		t.Fatal("did not insert cached settings between AUD and SEI on a large IDR")
	}

	var incomplete h264Viewer
	incomplete.next(&videoFrame{data: h264Stream(3, h264TestSPS, h264TestPPS0), h264Discontinuity: true}) // no delimiter after PPS
	if got := incomplete.next(&videoFrame{data: append(bare, follow...), h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("used a PPS interrupted by the second loss")
	}
}

func TestH264RecoveryWithSplitStartBeforeFullRead(t *testing.T) {
	var v h264Viewer
	prefix := []byte{0, 0, 0, 1, 0x41}
	first := append(testRecoveryAU(true), prefix...)
	if got := v.next(&videoFrame{data: first, h264Discontinuity: true}); len(got) > 0 {
		t.Fatal("resumed without first_mb_in_slice")
	}
	full := bytes.Repeat([]byte{0xbb}, maxFrameBytes)
	if got := v.next(&videoFrame{data: full}); !bytes.Equal(got, testRecoveryAU(true)) {
		t.Fatal("did not emit just the complete recovery IDR")
	}
	tail := append([]byte{0xcc}, testRecoveryAU(false)...)
	want := bytes.Join([][]byte{prefix, full, {0xcc}}, nil)
	if got := v.next(&videoFrame{data: tail}); !bytes.Equal(got, want) {
		t.Fatal("lost the split start or bytes of the full read")
	}
}

func TestH264RecoverySafetyBudget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key        bool
		size       int
		recovering bool
	}{
		{"at_limit", true, maxH264RecoveryBytes, true},
		{"oversized_IDR", true, maxH264RecoveryBytes + 1, true},
		{"oversized_dependent", false, maxH264RecoveryBytes + 1, true},
		{"healthy_at_limit", true, maxH264RecoveryBytes, false},
		{"healthy_oversized_IDR", true, maxH264RecoveryBytes + 1, false},
		{"healthy_oversized_dependent", false, maxH264RecoveryBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v h264Viewer
			sent := 0
			send := func(data []byte, _ uint64) error { sent += len(data); return nil }
			start := testRecoveryAU(tc.key)
			if err := v.forward(&videoFrame{data: start, h264Discontinuity: tc.recovering}, send); err != nil {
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
			want := tc.size
			if !tc.key {
				follow = append(testRecoveryAU(true), follow...)
				want = len(testRecoveryAU(true))
			}
			err := v.forward(&videoFrame{data: follow}, send)
			if (tc.key || !tc.recovering) && tc.size > maxH264RecoveryBytes {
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

func TestH264RecoveryKeepsPPSBeforeLostHeader(t *testing.T) {
	for _, separator := range [][]byte{{0, 0, 1}, {0, 0, 0, 1}, {0, 0}} {
		var v h264Viewer
		// The first read ends just before a lost SEI header. This camera
		// sends its parameter sets only at startup.
		prefix := append(h264Stream(4, h264TestSPS, h264TestPPS0), separator...)
		v.next(&videoFrame{data: prefix})
		next := h264Stream(4, h264TestIDR, h264TestInter)
		got := v.next(&videoFrame{data: next, h264Discontinuity: true})
		var want []byte
		if len(separator) >= 3 {
			want = h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("separator %x: got %x, want %x", separator, got, want)
		}
	}
}

func TestH264RecoveryRequiresReferencedSettings(t *testing.T) {
	idr1 := []byte{0x65, 0xb4, 0xaa} // first slice, I, PPS 1
	for name, candidate := range map[string][]byte{
		"missing PPS":          h264Stream(4, idr1),
		"unrelated inline PPS": h264Stream(4, h264TestSPS, h264TestPPS0, idr1),
		"missing SPS":          h264Stream(4, []byte{0x68, 0x4a}, idr1), // PPS 1 refers to SPS 1
		"short slice":          h264Stream(4, []byte{0x65, 0xb0}),
	} {
		t.Run(name, func(t *testing.T) {
			var v h264Viewer
			v.next(&videoFrame{data: h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR), auAligned: true})
			if got := v.next(&videoFrame{data: candidate, auAligned: true, h264Discontinuity: true}); len(got) != 0 {
				t.Fatalf("recovered without matching settings: %x", got)
			}
			if got := v.next(&videoFrame{data: testRecoveryAU(false), auAligned: true}); len(got) != 0 {
				t.Fatal("sent a dependent picture before recovery")
			}
			key := h264Stream(4, h264TestSPS, h264TestPPS1, idr1)
			if got := v.next(&videoFrame{data: key, auAligned: true}); !bytes.Equal(got, key) {
				t.Fatalf("did not resume at matching IDR: %x", got)
			}
		})
	}
}

func TestH264RecoveryUsesOnlyProvenBoundaries(t *testing.T) {
	sets := h264Stream(4, h264TestSPS, h264TestPPS0)
	idr := h264Stream(4, h264TestIDR)
	want := h264Joined(sets, idr)
	for _, sep := range [][]byte{{0, 0, 1}, {0, 0, 0, 1}} {
		for split := 0; split < len(sep); split++ {
			var v h264Viewer
			v.next(&videoFrame{data: h264Joined(sets, sep[:split])})
			var gap h264GapPrefix
			gap.add(sep[split:])
			gap.add(h264TestSEI)
			got := v.next(&videoFrame{data: h264Joined(idr, testRecoveryAU(false)), h264Discontinuity: true, h264GapPrefix: gap})
			if !bytes.Equal(got, want) {
				t.Errorf("separator %x split at %d: got %x, want %x", sep, split, got, want)
			}
		}
	}
	// The missing read contains the last byte of the PPS. A later start
	// code cannot prove the retained portion was complete.
	var v h264Viewer
	v.next(&videoFrame{data: sets[:len(sets)-1]})
	var gap h264GapPrefix
	gap.add(sets[len(sets)-1:])
	gap.add(idr)
	if got := v.next(&videoFrame{data: h264Joined(idr, testRecoveryAU(false)), h264Discontinuity: true, h264GapPrefix: gap}); len(got) != 0 {
		t.Fatal("used missing payload to complete a PPS")
	}
}

func TestH264RecoverySelectsReferencedInlineSPS(t *testing.T) {
	sps1 := bytes.Clone(h264TestSPS)
	sps1[4] = 0x50 // seq_parameter_set_id 1
	for _, sets := range [][][]byte{
		{h264TestSPS, sps1, h264TestPPS0},
		{sps1, h264TestSPS, h264TestPPS0},
	} {
		var v h264Viewer
		key := h264Stream(4, append(sets, h264TestIDR)...)
		got := v.next(&videoFrame{data: key, auAligned: true, h264Discontinuity: true})
		// Existing players start at the last SPS before the IDR.
		offset, ok := h264RandomAccessOffset(got)
		if !ok || !bytes.Equal(got[offset:], h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)) {
			t.Errorf("missing referenced SPS at random access point: %x", got)
		}
		// The next loss must not restore an unrelated SPS from this unit.
		got = v.next(&videoFrame{data: h264Stream(4, h264TestIDR), auAligned: true, h264Discontinuity: true})
		if !bytes.Equal(got, h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)) {
			t.Errorf("cached the wrong SPS: %x", got)
		}
	}
}

func TestH264RecoverySwitchesBetweenAdvertisedSettings(t *testing.T) {
	sps1 := bytes.Clone(h264TestSPS)
	sps1[4] = 0x50
	pps1 := []byte{0x68, 0x4a} // PPS 1 refers to SPS 1
	idr1 := []byte{0x65, 0xb4, 0xaa}
	key := h264Stream(4, h264TestSPS, sps1, h264TestPPS0, pps1, h264TestIDR)
	var v h264Viewer
	var camera h264ParameterSets
	v.next(&videoFrame{data: key, auAligned: true})
	camera.inline(key, true)
	// With a full-sized picture the settings are a separate wire message.
	// A later switch must not rewrite bytes already passed to Send.
	var sent []byte
	large := append(h264Stream(4, h264TestIDR), bytes.Repeat([]byte{0xaa}, maxFrameBytes)...)
	v.recovering = true
	if err := v.picture(large, func(data []byte) error {
		if sent == nil {
			sent = data
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range [][][]byte{{sps1, pps1, idr1}, {h264TestSPS, h264TestPPS0, h264TestIDR}} {
		bare, want := h264Stream(4, cfg[2]), h264Stream(4, cfg...)
		if got := v.next(&videoFrame{data: bare, auAligned: true, h264Discontinuity: true}); !bytes.Equal(got, want) {
			t.Errorf("recovering viewer got %x, want %x", got, want)
		}
		if got, _ := camera.inline(bare, true); !bytes.Equal(got, want) {
			t.Errorf("late viewer got %x, want %x", got, want)
		}
		if !bytes.Equal(sent, h264Stream(4, h264TestSPS, h264TestPPS0)) {
			t.Fatal("switching SPS changed previously sent settings")
		}
	}
}

func TestH264RecoveryChangedZeroBeforeGap(t *testing.T) {
	// The new PPS changes 0f to 00. The dropped 8f rules out a start code.
	var v h264Viewer
	v.next(&videoFrame{data: h264Stream(4, h264TestSPS, []byte{0x68, 0xcd, 0x0f, 0x20}, h264TestIDR), auAligned: true})
	v.next(&videoFrame{data: h264Stream(4, []byte{0x68, 0xcd, 0})})
	var gap h264GapPrefix
	gap.add([]byte{0x8f, 0x20})
	next := h264Stream(4, h264TestIDR, h264TestInter)
	if got := v.next(&videoFrame{data: next, h264Discontinuity: true, h264GapPrefix: gap}); len(got) > 0 {
		t.Errorf("reused a superseded PPS: %x", got)
	}
}

func TestH264RecoveryInterruptedReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial []byte
		resume  bool
	}{
		{"changed PPS", h264TestPPS0New[:3], false},
		{"changed SPS", h264TestSPSNew[:5], false},
		{"matching prefix", h264TestPPS0[:3], true},
		{"other PPS", h264TestPPS1[:3], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v h264Viewer
			key := h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
			v.next(&videoFrame{data: key, auAligned: true})
			// Prime the serialized cache as well as the parsed parameter sets.
			v.next(&videoFrame{data: h264Stream(4, h264TestIDR), auAligned: true, h264Discontinuity: true})
			v.next(&videoFrame{data: h264Stream(4, tc.partial)})
			got := v.next(&videoFrame{data: h264Stream(4, h264TestIDR, h264TestInter), h264Discontinuity: true})
			if tc.resume && !bytes.Equal(got, key) || !tc.resume && len(got) > 0 {
				t.Fatalf("resume=%v, got %x", tc.resume, got)
			}
			replacement := h264Stream(4, h264TestSPSNew, h264TestPPS0New, h264TestIDR)
			if got := v.next(&videoFrame{data: replacement, auAligned: true}); !bytes.Equal(got, replacement) {
				t.Fatalf("did not resume on complete replacement: %x", got)
			}
		})
	}
}

func TestH264RecoveryRejectsDamagedNativeBuffers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aligned bool
		flags   uint32
	}{
		{"driver error", true, v4l2BufFlagError},
		{"clipped with driver error", false, v4l2BufFlagError},
		{"consecutive clipped pictures", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, stop := newTestHub(t)
			defer stop()
			id, ch, err := h.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			defer h.unsubscribe(id)
			var v h264Viewer
			emit := (&VideoService{logger: zap.NewNop()}).nativeH264Emit("test", h.produceCaptured)
			clean := frameTimestamp{auAligned: true, sequenceValid: true}
			for i := 0; i <= cap(ch); i++ {
				emit(testRecoveryAU(false), clean)
			}
			for len(ch) > 0 {
				v.next(<-ch)
			}
			if h.drops(id) != 1 {
				t.Fatal("expected one subscriber drop")
			}
			key := h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
			for range 2 {
				emit(key, frameTimestamp{auAligned: tc.aligned, nativeFlags: tc.flags, sequenceValid: true})
				if got := v.next(<-ch); len(got) != 0 {
					t.Fatal("sent damaged keyframe")
				}
			}
			emit(testRecoveryAU(false), clean)
			if got := v.next(<-ch); len(got) != 0 {
				t.Fatal("sent dependent picture after damage")
			}
			// A late viewer also depends on the capture's cache.
			lateID, late, err := h.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			defer h.unsubscribe(lateID)
			bare := h264Stream(4, h264TestIDR)
			emit(bare, clean)
			got, joined := v.next(<-ch), (<-late).data
			if tc.flags == 0 {
				if !bytes.Equal(got, key) || !bytes.Equal(joined, key) {
					t.Fatalf("lost delimited settings before local clipping: active %x, late %x", got, joined)
				}
			} else if len(got) != 0 || !bytes.Equal(joined, bare) {
				t.Fatal("cached settings from a driver error")
			}
			emit(key, clean)
			if got := v.next(<-ch); !bytes.Equal(got, key) {
				t.Fatalf("did not resume at clean IDR: %x", got)
			}
		})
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
	// The IDR needs two messages. The next picture's four-byte start code
	// spans two reads and the last, nearly full read contains multiple pictures.
	key := append(testRecoveryAU(true), bytes.Repeat([]byte{0xaa}, maxFrameBytes)...)
	next := append([]byte{0}, testRecoveryAU(false)...)
	next = append(next, bytes.Repeat([]byte{0xbb}, maxFrameBytes-64)...)
	delta := testRecoveryAU(false)
	reads := [][]byte{
		key[:maxFrameBytes],
		append(bytes.Clone(key[maxFrameBytes:]), next[:2]...),
		next[2:4],
		bytes.Join([][]byte{next[4:], delta, delta}, nil),
	}
	for i, data := range reads {
		ch <- &videoFrame{data: data, codec: agentpb.VideoCodec_VIDEO_CODEC_H264, tsNs: uint64(i + 1), h264Discontinuity: i == 0}
	}
	h.mu.Lock()
	h.subs[id].closed = true
	close(ch)
	h.mu.Unlock()
	_ = (&VideoService{}).pumpFrames(stream, h, id, ch)
	if want := []uint64{1, 1, 2, 4}; !slices.Equal(stream.timestamps, want) {
		t.Fatalf("message timestamps %v, want the first read of each picture %v", stream.timestamps, want)
	}
	for _, data := range stream.frames {
		if len(data) > maxFrameBytes {
			t.Fatal("oversized wire message")
		}
	}
	if !bytes.Equal(bytes.Join(stream.frames, nil), bytes.Join([][]byte{key, next, delta}, nil)) {
		t.Fatal("resumed data changed during message splitting")
	}
}
