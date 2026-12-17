package services

import (
	"bytes"
	"context"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func testRecoveryAU(key bool) []byte {
	if key {
		return []byte{0, 0, 1, 7, 0x42, 0, 0, 1, 8, 0x80, 0, 0, 1, 0x65, 0xb8, 0xaa}
	}
	return []byte{0, 0, 1, 0x41, 0xc0, 0xbb}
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

// A byte-stream read is only a fragment. A single high-detail 4K picture can
// span many reads and exceed the recovery buffer without any queue loss.
func TestH264LargeFragmentedPicture(t *testing.T) {
	var fast, slow h264Viewer
	key := testRecoveryAU(true)
	large := append(bytes.Clone(key), bytes.Repeat([]byte{0xaa}, 2*maxFrameBytes)...)
	// The slow viewer missed a chunk just before this keyframe. It must skip
	// the oversized picture while the healthy viewer receives every byte.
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
	// This encoder sent its parameter sets only at the start of the large IDR.
	bareIDR := []byte{0, 0, 1, 0x65, 0xb8, 0xcc}
	for _, chunk := range [][]byte{continuation, dependent, bareIDR[:2], bareIDR[2:]} {
		if got := fast.next(&videoFrame{data: chunk}); !bytes.Equal(got, chunk) {
			t.Fatal("healthy stream changed after oversized picture")
		}
		if got := slow.next(&videoFrame{data: chunk}); len(got) != 0 {
			t.Fatal("resumed before the next complete IDR")
		}
	}
	got := slow.next(&videoFrame{data: dependent})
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
