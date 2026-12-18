package services

import (
	"bytes"
	"testing"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestH264PumpRecoversAfterLostParameterSetChange(t *testing.T) {
	// Both definitions of PPS 0 refer to SPS 0. Only the entropy coding
	// mode bit changes, so even losing just that byte can break decoding.
	cabac := []byte{0x68, 0xeb, 0xcc, 0xb2, 0x2c}
	cavlc := []byte{0x68, 0xcb, 0xcc, 0xb2, 0x2c}
	cabacOn := h264Stream(4, h264TestSPSNew, cabac)
	cabacOff := h264Stream(4, h264TestSPSNew, cavlc)
	otherSPS := h264Stream(4, h264TestSPS, cavlc)
	ppsStart := len(h264Stream(4, h264TestSPSNew))
	modeByte := ppsStart + 5 // four-byte start code and NAL header

	for _, tc := range []struct {
		name               string
		before, after      []byte
		lostStart, lostEnd int
		splitSuffix        bool
	}{
		{"whole PPS", cabacOn, cabacOff, ppsStart, len(cabacOff), false},
		{"only changed PPS byte", cabacOn, cabacOff, modeByte, modeByte + 1, false},
		{"changed PPS byte then bytewise suffix", cabacOn, cabacOff, modeByte, modeByte + 1, true},
		{"reverse PPS change", cabacOff, cabacOn, ppsStart, len(cabacOn), false},
		{"changed PPS behind unchanged SPS", cabacOn, cabacOff, 0, len(cabacOff), false},
		{"whole SPS and PPS", cabacOff, otherSPS, 0, len(otherSPS), false},
		{"SPS split after NAL header", cabacOff, otherSPS, 5, len(otherSPS), false},
		{"unchanged PPS", cabacOn, cabacOn, ppsStart, len(cabacOn), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Distinct slice payloads identify which keyframes made it through.
			key := func(tag byte) []byte { return append(h264Stream(4, h264TestIDR), tag) }
			start, bare, switched, fresh := key(1), key(2), key(3), key(4)
			p := h264Stream(4, h264TestInter)
			chunks := [][]byte{
				tc.before, start, p, p,
				p, // dropped picture, recover using settings sent only at startup
				bare, p, p, h264Joined(p, tc.after[:tc.lostStart]),
				tc.after[tc.lostStart:tc.lostEnd], // dropped settings, same IDs
			}
			suffix := tc.after[tc.lostEnd:]
			if tc.splitSuffix {
				// The first read after the gap cannot yet finish the PPS.
				for i := range suffix {
					chunks = append(chunks, suffix[i:i+1])
				}
				suffix = nil
			}
			// Switch back in the same read. Later settings must not change
			// the pair used by the first keyframe in this read.
			chunks = append(chunks, h264Joined(suffix, switched, p, tc.before), fresh, p, p)
			wantFast := h264Joined(chunks[:len(chunks)-1]...)
			slow, fast := pumpH264WithDrops(t, chunks, false, 4, 9)
			if !bytes.Equal(fast, wantFast) {
				t.Errorf("fast viewer got %x, want all complete pictures %x", fast, wantFast)
			}
			prefix := h264Joined(tc.before, start, p, p, tc.before, bare, p, p, p)
			tail, ok := bytes.CutPrefix(slow, prefix)
			if !ok {
				t.Fatalf("slow viewer got %x, want send-once recovery prefix %x", slow, prefix)
			}
			recovery, ok := bytes.CutSuffix(tail, h264Joined(tc.before, fresh, p))
			if !ok {
				t.Fatalf("slow viewer missed the first IDR with fresh settings or its dependent picture, got %x", tail)
			}
			// The hub received the whole update, so the very first intact IDR
			// is usable even though this viewer missed the changed bytes.
			if want := h264Joined(tc.after, switched, p); !bytes.Equal(recovery, want) {
				t.Errorf("slow viewer got %x after loss, want recovery with current settings %x", recovery, want)
			}
		})
	}
}

func TestH264RecoveryDeliversSettingsFirstUsedAfterTheKeyframe(t *testing.T) {
	key := h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
	sps1 := bytes.Clone(h264TestSPS)
	sps1[4] = 0x50
	pps1 := []byte{0x68, 0x4a}        // PPS 1 refers to SPS 1
	inter := []byte{0x41, 0xd0, 0xaa} // first slice, P, PPS 1
	idr := []byte{0x65, 0xb4, 0xaa}   // first slice, I, PPS 1
	for _, tc := range []struct {
		name                 string
		skipped, later, want []byte
	}{
		{"dependent picture", h264Stream(4, h264TestPPS1, h264TestInter),
			h264Stream(4, inter), h264Stream(4, h264TestSPS, h264TestPPS0, h264TestPPS1, inter)},
		{"another sequence", h264Stream(4, sps1, pps1, h264TestInter),
			h264Stream(4, idr), h264Stream(4, sps1, pps1, idr)},
		{"PPS before first use", h264Stream(4, sps1, h264TestInter),
			h264Stream(4, h264TestAUD, pps1, h264TestInter), h264Stream(4, h264TestAUD, sps1, pps1, h264TestInter)},
		{"inline replacement", h264Stream(4, sps1, pps1, h264TestInter),
			h264Stream(4, h264TestPPS1, inter), h264Stream(4, h264TestPPS1, inter)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v h264Viewer
			if got := v.next(&videoFrame{data: tc.skipped, auAligned: true, h264Discontinuity: true}); len(got) != 0 {
				t.Fatalf("sent dependent picture during recovery: %x", got)
			}
			if got := v.next(&videoFrame{data: key, auAligned: true}); !bytes.Equal(got, key) {
				t.Fatalf("changed self-contained keyframe: %x", got)
			}
			if got := v.next(&videoFrame{data: tc.later, auAligned: true}); !bytes.Equal(got, tc.want) {
				t.Fatalf("first use got %x, want %x", got, tc.want)
			}
			if got := v.next(&videoFrame{data: tc.later, auAligned: true}); !bytes.Equal(got, tc.later) {
				t.Fatalf("repeated settings after delivery: %x", got)
			}
		})
	}
}

func TestH264RecoveryAfterLostSettingsAndDamagedBuffer(t *testing.T) {
	h, stop := newTestHub(t)
	defer stop()
	id, ch, err := h.subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(id)
	const codec = agentpb.VideoCodec_VIDEO_CODEC_H264
	clean := frameTimestamp{auAligned: true}
	old := h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
	replacement := h264Stream(4, h264TestSPS, h264TestPPS0New, h264TestIDR)
	for range cap(ch) {
		h.produceCaptured(old, clean, codec)
	}
	h.produceCaptured(replacement, clean, codec)
	if h.drops(id) != 1 {
		t.Fatal("expected to drop only the replacement")
	}
	var viewer h264Viewer
	for len(ch) > 0 {
		if got := viewer.next(<-ch); !bytes.Equal(got, old) {
			t.Fatalf("queued picture changed before loss, got %x", got)
		}
	}

	// The loss marker lands on a driver-error buffer. Its contents cannot
	// undo the replacement or make the viewer forget the gap.
	damaged := frameTimestamp{auAligned: true, h264Damaged: true, nativeFlags: v4l2BufFlagError}
	h.produceCaptured(old, damaged, codec)
	if got := viewer.next(<-ch); len(got) != 0 {
		t.Fatalf("sent damaged buffer %x", got)
	}
	h.produceCaptured(h264Stream(4, h264TestIDR), clean, codec)
	if got := viewer.next(<-ch); !bytes.Equal(got, replacement) {
		t.Fatalf("first clean IDR got %x, want replacement settings %x", got, replacement)
	}
}

func TestH264SettingsFollowTheEncoderAcrossQueueLoss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native bool
	}{
		{"pixel decoder restarted", true},
		{"encoder restarted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, stop := newTestHub(t)
			defer stop()
			const codec = agentpb.VideoCodec_VIDEO_CODEC_H264
			if tc.native {
				detach := h.feedDerivedLayer(&derivedLayer{format: codec})
				defer detach()
			}
			id, ch, err := h.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			defer h.unsubscribe(id)
			stamp := frameTimestamp{auAligned: true, native: tc.native}
			for range cap(ch) {
				h.produceCaptured(testRecoveryAU(true), stamp, codec)
			}
			sets := h264Stream(4, h264TestSPS, h264TestPPS0New)
			h.produceCaptured(h264Joined(sets, h264Stream(4, h264TestIDR)), stamp, codec)
			if h.drops(id) != 1 {
				t.Fatal("expected to drop only the settings update")
			}
			var viewer h264Viewer
			for len(ch) > 0 {
				viewer.next(<-ch)
			}
			h.encodedStreamRestarted()
			// A full-size keyframe leaves no room to inline settings.
			key := h264Stream(4, h264TestIDR)
			key = append(key, bytes.Repeat([]byte{0xab}, maxFrameBytes-len(key))...)
			h.produceCaptured(key, stamp, codec)
			got := viewer.next(<-ch)
			if tc.native {
				if !bytes.Equal(got, h264Joined(sets, key)) {
					t.Fatal("lost the active camera settings during a decoder restart")
				}
			} else if len(got) > 0 {
				t.Fatal("replayed settings from the previous encoder")
			}
		})
	}
}

func TestH264EncoderRestartDiscardsUnfinishedPicture(t *testing.T) {
	h, stop := newTestHub(t)
	defer stop()
	id, ch, err := h.subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(id)
	push := func(data []byte) {
		h.produceCaptured(data, frameTimestamp{}, agentpb.VideoCodec_VIDEO_CODEC_H264)
	}
	var viewer h264Viewer
	check := func(want []byte) {
		t.Helper()
		if got := viewer.next(<-ch); !bytes.Equal(got, want) {
			t.Fatalf("sent %x, want %x", got, want)
		}
	}

	// Leave both reads queued across the restart. The first picture is
	// complete, but the second loses its last byte when the encoder stops.
	key := testRecoveryAU(true)
	push(key)
	push(key[:len(key)-1])
	h.encodedStreamRestarted()
	push(h264Stream(4, h264TestIDR))
	check(nil)
	check(key)
	check(nil) // The new start code cannot delimit the old picture.

	push(key)
	check(nil) // The bare IDR cannot borrow the previous encoder's settings.
	push(testRecoveryAU(false))
	check(key)
}
