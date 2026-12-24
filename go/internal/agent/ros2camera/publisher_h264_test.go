package ros2camera

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
	"github.com/wendylabsinc/wendy/go/internal/testfixture/go2video"
)

// Two 640x360 red frames from x264, without the optional encoder SEI.
// Keep a real, independently decodable picture even in tests without GStreamer.
func probeH264Stream(t *testing.T) (sps, pps, idr, inter []byte) {
	t.Helper()
	parse := func(s string) []byte {
		data, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	return parse("000000016764001eacd940a02ff97011000003000100000300320f162d96"),
		parse("0000000168ebe3cb22c0"),
		parse("000001658884002ffffedb5bf32c960a2ab0c9b1c2e6aebf5c3ab2f770a940d19433b4f25ea66000000300000300000a39781f5a640f09a95000000760018109485403e43b03543c050c758a7100204000000300000300000300000300002de1"),
		parse("000001419a216c42bffe384000000300001b30")
}

func TestManagerRejectsH264WithoutPicture(t *testing.T) {
	sps, pps, idr, inter := probeH264Stream(t)
	good := bytes.Join([][]byte{sps, pps, idr}, nil)
	sei := []byte{0, 0, 1, 6, 5, 1, 42, 0x80}
	for _, tc := range []struct {
		name  string
		parts [][]byte
	}{
		{"settings and SEI", [][]byte{sps, pps, sei}},
		{"inter picture", [][]byte{sps, pps, inter}},
		{"missing settings", [][]byte{idr}},
		{"wrong PPS", [][]byte{sps, {0, 0, 1, 0x68, 0x5e, 0x3c, 0x80}, idr}},
		{"truncated IDR", [][]byte{sps, pps, idr[:6]}},
		{"truncated IDR before SEI", [][]byte{sps, pps, idr[:6], sei}},
		{"incomplete coded data", [][]byte{sps, pps, idr[:9], sei}},
		{"incomplete SPS", [][]byte{sps[:10], pps, idr}},
		{"truncated first macroblock", [][]byte{sps, pps, idr[:12]}},
		{"concealed loss", [][]byte{sps, pps, idr[:17]}},
		{"partial slice", [][]byte{sps, pps, idr[:30]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				view := f.open(t.Context())
				f.publish(old, go2video.Payload(good, 1))
				defer f.requireView(t, view)()
				f.announce(old, next)
				time.Sleep(6100 * time.Millisecond)
				f.checkSubscriptions(t, old, next)
				f.publish(next, go2video.Payload(bytes.Join(tc.parts, nil), 2))
				if f.writer.frames != 1 {
					t.Fatal("unusable replacement reached the loopback")
				}
				f.publish(old, go2video.Payload(inter, 3))
				f.checkSubscriptions(t, old)
				if f.writer.frames != 2 || !bytes.Equal(f.writer.data, inter) {
					t.Fatal("returning publisher lost its first frame")
				}
			})
		})
	}
}

func TestManagerRecoversSplitH264Keyframe(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	aud := []byte{0, 0, 0, 1, 9, 0x10}
	var output []byte
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		// Join partway through a GOP. Setup packets may arrive back-to-back
		// and normal frame jitter can put the IDR inside the write interval.
		for i, unit := range [][]byte{sps, pps, inter, inter, inter, inter} {
			f.publish(next, go2video.Payload(unit, uint64(i)))
			if f.writer.frames != 0 || len(view) != 0 {
				t.Fatal("opened before an independently decodable picture")
			}
			f.checkSubscriptions(t, old, next)
		}
		time.Sleep(20 * time.Millisecond)
		f.publish(next, go2video.Payload(append(aud, idr...), 7))
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, next)
		output = f.writer.data
		if f.writer.frames != 1 || !bytes.Equal(output, bytes.Join([][]byte{aud, sps, pps, idr}, nil)) {
			t.Fatal("expected a single keyframe with settings after the delimiter")
		}
	})
	if os.Getenv("WENDY_GO2_DECODE_FIXTURE") == "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := go2video.Decode(ctx, output, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagerForgetsH264SettingsBetweenProbes(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, _ := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, first, next := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		old.Type, first.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, first, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, first)
		f.publish(first, go2video.Payload(bytes.Join([][]byte{sps, pps}, nil), 1))
		time.Sleep((firstFrameTimeout - writerSilence) / 2)
		f.checkSubscriptions(t, old, next)
		f.publish(next, go2video.Payload(idr, 2))
		if f.writer.frames != 0 || len(view) != 0 {
			t.Fatal("new encoder borrowed the previous probe's settings")
		}
		time.Sleep(minFrameInterval)
		f.publish(next, go2video.Payload(full, 3))
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, next)
		if f.writer.frames != 1 || !bytes.Equal(f.writer.data, full) {
			t.Fatal("changed the self-contained keyframe")
		}
	})
}

func requireH264Decoder(t *testing.T) {
	t.Helper()
	if systemH264Decoder() == nil {
		if os.Getenv("WENDY_GO2_DECODE_FIXTURE") == "1" {
			t.Fatal("H.264 fixture requires the system libavcodec decoder")
		}
		t.Skip("system libavcodec decoder unavailable")
	}
}

func TestManagerContinuesSplitH264AfterRecovery(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = "unitree_go/msg/Go2FrontVideoData", "unitree_go/msg/Go2FrontVideoData"
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		for i := range 5 {
			for j, unit := range [][]byte{sps, pps, idr} {
				f.publish(next, go2video.Payload(unit, uint64(i*4+j)))
				time.Sleep(time.Millisecond)
			}
			if !bytes.Equal(f.writer.data, full) || f.writer.frames != 2*i+1 {
				t.Fatalf("split picture %d lost or delivered without its settings (frames=%d)", i, f.writer.frames)
			}
			time.Sleep(47 * time.Millisecond)
			f.publish(next, go2video.Payload(inter, uint64(i*4+3)))
			if !bytes.Equal(f.writer.data, inter) || f.writer.frames != 2*i+2 {
				t.Fatalf("lost dependent picture %d", i)
			}
			time.Sleep(50 * time.Millisecond)
		}
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, next)
	})
}

func TestManagerMovesPastConcealedH264(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, _ := probeH264Stream(t)
	good := bytes.Join([][]byte{sps, pps, idr}, nil)
	bad := bytes.Join([][]byte{sps, pps, idr[:17]}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, next, healthy := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		old.Type, next.Type, healthy.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next, healthy)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		for i := range 10 {
			f.publish(next, go2video.Payload(bad, uint64(i)))
			if f.writer.frames != 0 {
				t.Fatal("concealed picture opened the camera")
			}
			f.publish(healthy, go2video.Payload(good, uint64(i)))
			if f.writer.frames > 0 {
				break
			}
			time.Sleep(time.Second)
		}
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, healthy)
		if !bytes.Equal(f.writer.data, good) {
			t.Fatal("did not promote the intact picture")
		}
	})
}

func TestManagerNoDecoderKeepsSelectedH264(t *testing.T) {
	sps, pps, idr, _ := probeH264Stream(t)
	good := bytes.Join([][]byte{sps, pps, idr}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.manager.h264Decoder = func() h264Decoder { return nil }
		view := f.open(t.Context())
		f.publish(old, go2video.Payload(good, 1))
		defer f.requireView(t, view)()
		f.announce(old, next)
		time.Sleep(6100 * time.Millisecond)
		f.publish(next, go2video.Payload(good, 2))
		if f.writer.frames != 1 {
			t.Fatal("unverified picture reached the loopback")
		}
		f.publish(old, go2video.Payload(good, 3))
		f.checkSubscriptions(t, old)
		if f.writer.frames != 2 {
			t.Fatal("missing decoder blocked ordinary H.264 pass-through")
		}
	})
}

func TestManagerRejectsMissingH264Slice(t *testing.T) {
	requireH264Decoder(t)
	// Red 640x360 IDR with two complete slices. Omitting the second
	// can produce a frame with no error from the receive call.
	full, err := hex.DecodeString(
		"0000000167641016acb81405ff2e022000000300200000030280800000000168ee0f2c8b" +
			"00000165888404bffee8c9fccb2b2fe3d437b34629b349a71cc23d1d30eaf51ca3e4368c45e5110c00000300000300000300c003a02c69759100dd780000064800d784b426a1d41701a81de2823a8b09" +
			"0000016500f0888404bffee8c9fccb2b2fe3d437b34629b349a71cc23d1d30eaf51ca3e4368c45e5110c00000300000300000300c003a02c69759100dd780000064800d784b426a1d41701a81de2827141")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		f.publish(next, go2video.Payload(full[:116], 1))
		if f.writer.frames != 0 || len(view) != 0 {
			t.Fatal("an incomplete two-slice picture displaced the original")
		}
		time.Sleep(minFrameInterval)
		f.publish(next, go2video.Payload(full, 2))
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, next)
		if !bytes.Equal(f.writer.data, full) {
			t.Fatal("did not preserve the complete two-slice picture")
		}
	})
}

func TestManagerReopensSplitH264Replacement(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		publish := func() {
			for i, unit := range [][]byte{sps, pps, idr} {
				f.publish(next, go2video.Payload(unit, uint64(i)))
				time.Sleep(time.Millisecond)
			}
		}
		publish()
		release := f.requireView(t, view)
		release()
		f.checkSubscriptions(t)
		f.announce(next)
		var reopened fakeWriter
		f.manager.newWriter = func(string) cameraWriter { return &reopened }
		view = f.open(t.Context())
		f.checkSubscriptions(t, next)
		time.Sleep(100 * time.Millisecond)
		f.publish(next, go2video.Payload(idr, 4))
		if reopened.frames != 0 || len(view) != 0 {
			t.Fatal("reused settings from before the release")
		}
		time.Sleep(100 * time.Millisecond)
		f.publish(next, go2video.Payload(inter, 5))
		if reopened.frames != 0 || len(view) != 0 {
			t.Fatal("a dependent picture opened the stream without a keyframe")
		}
		time.Sleep(18 * time.Millisecond)
		publish()
		defer f.requireView(t, view)()
		if reopened.frames != 1 || !bytes.Equal(reopened.data, bytes.Join([][]byte{sps, pps, idr}, nil)) {
			t.Fatal("missing fresh picture on rejoin")
		}
	})
}

func TestManagerRecoveredH264ToleratesJitter(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		f.publish(next, go2video.Payload(full, 0))
		defer f.requireView(t, view)()
		start := time.Now()
		// 30 fps. A late dependent picture must not suppress the next
		// independent picture or break every following group.
		for i := 1; i <= 90; i++ {
			at := time.Duration(i) * time.Second / 30
			if i%30 == 29 {
				at += 5 * time.Millisecond
			}
			time.Sleep(at - time.Since(start))
			data := inter
			if i%30 == 0 {
				data = full
			}
			f.publish(next, go2video.Payload(data, uint64(i)))
			if f.writer.frames != i+1 || !bytes.Equal(f.writer.data, data) {
				t.Fatalf("frame %d lost on a jittery 30 fps stream", i)
			}
		}
		// The allowance is bounded. Once a reference really is dropped,
		// wait for the next keyframe before forwarding dependent pictures.
		for i := range 10 {
			f.publish(next, go2video.Payload(inter, uint64(91+i)))
		}
		written := f.writer.frames
		if written > 92 {
			t.Fatal("unbounded burst")
		}
		time.Sleep(100 * time.Millisecond)
		f.publish(next, go2video.Payload(inter, 101))
		if f.writer.frames != written {
			t.Fatal("forwarded a dependent picture after dropping its reference")
		}
		time.Sleep(10 * time.Millisecond)
		f.publish(next, go2video.Payload(full, 102))
		if f.writer.frames != written+1 || !bytes.Equal(f.writer.data, full) {
			t.Fatal("did not resume at the next keyframe")
		}
	})
}

// Three 640x360 pictures, red then green twice. The second green picture
// depends on the first one. Dropping it produces two red pictures without
// a decoder error. Exclude the encoder metadata from the reference.
func colorSequence(t *testing.T) (key, ref, dependent []byte) {
	t.Helper()
	parse := func(s string) []byte {
		data, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	key = parse("000000010910000000016764001eacb405017fcb8088000003000800000301e078b1750000000168ef0f2c8b" +
		"0000016588840bfffedb5bf32c960a2ab0c9b1c2e6aebf5c3ab2f770a940d19433b4f25ea66000000300000300000a39781f5a640f09a95000000760018109485403e43b03543c050c758a7100204000000300000300000300000300002de1")
	ref = parse("000000010930000001419a21cf03f008281f808e05601fe857fffe384000000300001b30")
	dependent = parse("000000010930000001419a46213ffdf10000030000030041c1")
	return key, ref, dependent
}

func TestManagerKeepsReferenceDuringH264Validation(t *testing.T) {
	requireH264Decoder(t)
	key, ref, dependent := colorSequence(t)
	for _, tc := range []struct {
		name             string
		reopen, overflow bool
	}{
		{"initial", false, false},
		{"returning viewer", true, false},
		{"bounded overflow", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				var out h264Recorder
				f.manager.newWriter = func(string) cameraWriter { return &out }
				f.announce(old, next)
				view := f.open(t.Context())
				time.Sleep(writerSilence)
				f.checkSubscriptions(t, old, next)
				if tc.reopen {
					f.publish(next, go2video.Payload(key, 0))
					f.requireView(t, view)()
					f.announce(next)
					out.Reset()
					view = f.open(t.Context())
					f.checkSubscriptions(t, next)
				}
				// Pin the ordering even on a machine that decodes the first
				// picture faster than the discovery loop dequeues the next.
				resume := make(chan struct{})
				f.manager.h264Decoder = func() h264Decoder {
					return func(data []byte) bool { <-resume; return systemH264Decoder()(data) }
				}
				send := func(data []byte, n uint64) {
					f.lease.samples <- rtps.Sample{Writer: next.GUID, Payload: go2video.Payload(data, n)}
				}
				send(key, 1)
				send(ref, 2)
				if tc.overflow {
					send(dependent, 3)
				}
				synctest.Wait()
				if len(view) != 0 || out.Len() != 0 {
					t.Fatal("unverified data reached the viewer")
				}
				close(resume)
				synctest.Wait()
				defer f.requireView(t, view)()
				time.Sleep(time.Second / 30)
				f.publish(next, go2video.Payload(dependent, 4))
				want := bytes.Join([][]byte{key, ref}, nil)
				if !tc.overflow {
					want = append(want, dependent...)
				}
				if !bytes.Equal(out.Bytes(), want) || f.manager.probeBytes != 0 {
					t.Fatalf("wrote %d bytes, want %d in dependency order, reserved %d", out.Len(), len(want), f.manager.probeBytes)
				}
				if tc.overflow {
					time.Sleep(100 * time.Millisecond)
					f.publish(next, go2video.Payload(key, 5))
					if !bytes.Equal(out.Bytes(), append(want, key...)) {
						t.Fatal("failed to resume at a new independent picture")
					}
				}
			})
		})
	}
}

type h264Recorder struct{ bytes.Buffer }

func (w *h264Recorder) WriteFrame(frame Frame) error { _, err := w.Write(frame.Data); return err }
func (*h264Recorder) Close() error                   { return nil }

func TestManagerRejectsH264ReferenceGap(t *testing.T) {
	requireH264Decoder(t)
	key, _, dependent := colorSequence(t)
	for _, tc := range []struct {
		name            string
		pending, reopen bool
	}{
		{"during takeover", true, false},
		{"after takeover", false, false},
		{"during rejoin", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				var out h264Recorder
				f.manager.newWriter = func(string) cameraWriter { return &out }
				f.announce(old, next)
				view := f.open(t.Context())
				time.Sleep(writerSilence)
				f.checkSubscriptions(t, old, next)
				if tc.reopen {
					f.publish(next, go2video.Payload(key, 0))
					f.requireView(t, view)()
					f.announce(next)
					out.Reset()
					view = f.open(t.Context())
					f.checkSubscriptions(t, next)
				}
				ready := make(chan struct{})
				f.manager.h264Decoder = func() h264Decoder {
					return func(data []byte) bool { <-ready; return systemH264Decoder()(data) }
				}
				send := func(data []byte, sn rtps.SequenceNumber) {
					f.lease.samples <- rtps.Sample{Writer: next.GUID, SN: sn, Payload: go2video.Payload(data, uint64(sn))}
					synctest.Wait()
				}
				send(key, 10)
				if !tc.pending {
					close(ready)
					synctest.Wait()
					time.Sleep(70 * time.Millisecond)
				}
				// The transport can drop a complete sample before the
				// manager sees it. A late copy must not restore continuity.
				send(dependent, 12)
				if tc.pending {
					close(ready)
					synctest.Wait()
				}
				defer f.requireView(t, view)()
				time.Sleep(70 * time.Millisecond)
				send(dependent, 11)
				send(dependent, 13)
				if !bytes.Equal(out.Bytes(), key) {
					t.Fatal("showed a picture without its reference")
				}
				time.Sleep(70 * time.Millisecond)
				send(key, 14)
				send(key, 14)
				if !bytes.Equal(out.Bytes(), bytes.Repeat(key, 2)) {
					t.Fatal("failed to resume exactly once on an independent picture")
				}
			})
		})
	}
}

func TestManagerAcceptsIndependentH264AfterReordering(t *testing.T) {
	requireH264Decoder(t)
	key, ref, dep := colorSequence(t)
	for _, tc := range []struct {
		name string
		late bool
		cut  int
	}{
		{"late independent picture", true, 0},
		{"missing slice body", false, 10},
		{"incomplete slice header", false, 11},
		{"gap just before keyframe", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				var out h264Recorder
				f.manager.newWriter = func(string) cameraWriter { return &out }
				f.announce(old, next)
				view := f.open(t.Context())
				time.Sleep(writerSilence)
				f.checkSubscriptions(t, old, next)
				send := func(sn rtps.SequenceNumber, data []byte) {
					f.lease.samples <- rtps.Sample{Writer: next.GUID, SN: sn, Payload: go2video.Payload(data, uint64(sn))}
					synctest.Wait()
				}
				if tc.late {
					send(11, ref)
					time.Sleep(time.Millisecond)
				}
				send(10, key)
				defer f.requireView(t, view)()
				time.Sleep(33 * time.Millisecond)
				if tc.cut > 0 {
					send(11, ref[:tc.cut])
				} else if !tc.late {
					send(11, ref)
				}
				time.Sleep(39 * time.Millisecond)
				send(12, dep)
				want := key
				if !tc.late && tc.cut == 0 {
					want = bytes.Join([][]byte{key, ref, dep}, nil)
				}
				if !bytes.Equal(out.Bytes(), want) {
					t.Fatalf("incorrect pictures before gap, wrote %d bytes", out.Len())
				}
				// The interval after the late picture is only 28 ms. A
				// missing sample does not make the next IDR dependent.
				time.Sleep(28 * time.Millisecond)
				send(14, key)
				if !bytes.Equal(out.Bytes(), bytes.Join([][]byte{want, key}, nil)) {
					t.Fatal("lost a complete keyframe after a sequence gap")
				}
			})
		})
	}
}

func TestManagerTriesLateH264WriterWhileTrialWaitsForKeyframe(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	good := bytes.Join([][]byte{sps, pps, idr}, nil)
	for _, tc := range []struct {
		name             string
		partial          []byte
		running, reverse bool
		first, interval  uint64
	}{
		{"settings during open", sps, false, false, 1, 1},
		{"dependent pictures during open", inter, false, false, 1, 1},
		{"settings during playback", sps, true, false, 1, 1},
		{"dependent pictures during playback", inter, true, false, 1, 1},
		{"opening across two second keyframes", sps, false, false, 16, 20},
		{"late trial with sparse keyframes", sps, false, false, 20, 40},
		{"late trial during playback", inter, true, false, 20, 20},
		{"current trial with sparse keyframes", sps, false, true, 20, 40},
		{"current trial during playback", inter, true, true, 20, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live, waiting := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				old.Type, live.Type, waiting.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				f.announce(old, waiting, live)
				f.frame = go2video.Payload(good, 1)
				view := f.open(t.Context())
				delay, deadline := 9100*time.Millisecond, firstFrameTimeout
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					delay, deadline = 6600*time.Millisecond, writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				time.Sleep(delay)
				f.checkSubscriptions(t, old, waiting)
				if tc.reverse {
					live, waiting = waiting, live
				}
				for n := uint64(1); time.Since(start) < deadline; n++ {
					f.publish(waiting, go2video.Payload(tc.partial, n))
					// Join partway through a group of pictures. Only a
					// complete keyframe can start the loopback stream.
					picture := inter
					if n >= tc.first && (n-tc.first)%tc.interval == 0 {
						picture = good
					}
					f.publish(live, go2video.Payload(picture, n))
					if f.writer.frames > before {
						if !tc.running {
							defer f.requireView(t, view)()
						}
						f.checkSubscriptions(t, live)
						if !bytes.Equal(f.writer.data, good) {
							t.Fatal("incomplete replacement picture")
						}
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				t.Fatalf("no independent picture by %s", deadline)
			})
		})
	}
}

func TestManagerKeepsBackupWhenSilentWriterJoins(t *testing.T) {
	for _, tc := range []struct {
		name                string
		video, two, running bool
		delay               time.Duration
	}{
		{"JPEG opening", false, false, false, 500 * time.Millisecond},
		{"JPEG playing", false, false, true, 500 * time.Millisecond},
		{"H264 opening", true, false, false, 500 * time.Millisecond},
		{"H264 playing", true, false, true, 500 * time.Millisecond},
		{"two active opening", true, true, false, 500 * time.Millisecond},
		{"two active playing", true, true, true, 500 * time.Millisecond},
		{"late keyframe opening", true, true, false, 2 * time.Second},
		{"late keyframe playing", true, true, true, 2 * time.Second},
		{"late JPEG opening", false, true, false, 2 * time.Second},
		{"late JPEG playing", false, true, true, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.video {
				requireH264Decoder(t)
			}
			synctest.Test(t, func(t *testing.T) {
				old, a, live, silent := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
				var dependent, key []byte
				if tc.video {
					for _, ep := range []*rtps.Endpoint{&old, &a, &live, &silent} {
						ep.Type = TypeGo2FrontVideo
					}
					sps, pps, idr, inter := probeH264Stream(t)
					key, dependent = bytes.Join([][]byte{sps, pps, idr}, nil), inter
				}
				f := newPublisherFixture(t, old)
				if tc.video {
					f.frame = go2video.Payload(key, 1)
				}
				if tc.two && !tc.video {
					f.announce(old, a)
				} else if tc.two {
					f.announce(old, a, live)
				} else {
					f.announce(old, live)
				}
				view := f.open(t.Context())
				join, deadline := 10*time.Second, firstFrameTimeout
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					join, deadline = 6500*time.Millisecond, writerIdleLimit
				}
				before := f.writer.frames
				for elapsed := time.Duration(0); elapsed < deadline; elapsed += 100 * time.Millisecond {
					if tc.two && !tc.video && elapsed == join-time.Second {
						f.announce(old, a, live)
					}
					if elapsed == join {
						f.announce(append(f.lease.Endpoints(), silent)...)
					}
					n := uint64(elapsed / time.Millisecond)
					if tc.two && tc.video {
						f.publish(a, go2video.Payload(dependent, n))
					}
					if elapsed >= join+tc.delay {
						f.publish(live, f.frame)
					} else if tc.video {
						f.publish(live, go2video.Payload(dependent, n))
					}
					if f.writer.frames > before {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				if !tc.running {
					defer f.requireView(t, view)()
				}
				f.checkSubscriptions(t, live)
				if f.writer.frames != before+1 || (tc.video && !bytes.Equal(f.writer.data, key)) {
					t.Fatalf("missing replacement picture before %s", deadline)
				}
			})
		})
	}
}

func TestManagerNewPublisherGetsFirstPictureWindow(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	for _, tc := range []struct {
		name        string
		joinMS      int
		single      bool
		removeOne   bool
		extraActive bool
	}{
		{name: "early", joinMS: 9500},
		{name: "two active", joinMS: 10100},
		{name: "short window", joinMS: 11500},
		{name: "late", joinMS: 13600},
		{name: "one active", joinMS: 12400, single: true},
		{name: "one disappears", joinMS: 12400, removeOne: true},
		{name: "three dependent senders", joinMS: 12400, extraActive: true},
	} {
		arrival := time.Duration(tc.joinMS) * time.Millisecond
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, a, b, live := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
				old.Type, a.Type, b.Type, live.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
				extra := imagePublisher(5)
				if tc.extraActive {
					extra, live = live, extra
					live.Type = TypeGo2FrontVideo
				}
				f := newPublisherFixture(t, old)
				if tc.single {
					f.announce(old, a)
				} else {
					f.announce(old, a, b)
				}
				view := f.open(t.Context())
				time.Sleep(writerSilence)
				// Backups send dependent pictures at 10 Hz. A new
				// writer joins with one independent picture per second.
				for elapsed := writerSilence + 100*time.Millisecond; elapsed < firstFrameTimeout; elapsed += 100 * time.Millisecond {
					time.Sleep(100 * time.Millisecond)
					if elapsed == arrival {
						if tc.single {
							f.checkSubscriptions(t, old, a)
						} else {
							f.checkSubscriptions(t, old, a, b)
						}
						// Retain activity timestamps even when removal and
						// discovery arrive together in the same snapshot.
						eps := f.lease.Endpoints()
						if tc.removeOne {
							eps = eps[:2] // old and a
						}
						if tc.extraActive {
							eps = append(eps, extra)
						}
						f.announce(append(eps, live)...)
					}
					n := uint64(elapsed / time.Millisecond)
					f.publish(a, go2video.Payload(inter, n))
					if !tc.single && (!tc.removeOne || elapsed < arrival) {
						f.publish(b, go2video.Payload(inter, n))
					}
					if tc.extraActive && elapsed >= arrival {
						f.publish(extra, go2video.Payload(inter, n))
					}
					if elapsed >= arrival && (elapsed-arrival)%time.Second == 0 {
						f.publish(live, go2video.Payload(full, n))
					}
					if f.writer.frames != 0 {
						break
					}
				}
				defer f.requireView(t, view)()
				f.checkSubscriptions(t, live)
				if !bytes.Equal(f.writer.data, full) || f.manager.probeBytes != 0 {
					t.Fatalf("wrong replacement picture or outstanding bytes: %d", f.manager.probeBytes)
				}
			})
		})
	}
}

func TestManagerOverlappingH264TrialsReleaseReaders(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, _ := probeH264Stream(t)
	good := go2video.Payload(bytes.Join([][]byte{sps, pps, idr}, nil), 100)
	for _, action := range []string{"original resumes", "first writer resumes", "first writer resumes after rotation", "other writer disappears", "first writer rejected", "damaged then intact", "intact then damaged", "cancel", "timeout"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, a, b := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				old.Type, a.Type, b.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				f.announce(old, a, b)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				view := f.open(ctx)
				time.Sleep(3 * time.Second)
				f.checkSubscriptions(t, old, a)
				// Neither sender has a keyframe yet. The initial trial
				// must stay eligible if the other one stops.
				for i := 1; i <= 30; i++ {
					time.Sleep(100 * time.Millisecond)
					for _, ep := range []rtps.Endpoint{a, b} {
						f.publish(ep, go2video.Payload(sps, uint64(i)))
					}
				}
				f.checkSubscriptions(t, old, a, b)
				if f.writer.frames != 0 || len(view) != 0 {
					t.Fatal("setup opened the camera")
				}
				winner := a
				switch action {
				case "original resumes":
					winner = old
				case "first writer resumes after rotation":
					time.Sleep(2500 * time.Millisecond)
				case "other writer disappears":
					f.announce(old, a)
					f.checkSubscriptions(t, old, a)
				case "first writer rejected":
					for range maxProbeFailures {
						time.Sleep(100 * time.Millisecond)
						f.publish(a, []byte("bad CDR"))
					}
					f.checkSubscriptions(t, old, b)
					winner = b
				case "damaged then intact", "intact then damaged":
					// Queue both writers on the same lease without letting the
					// first validation finish between sample deliveries.
					bad := go2video.Payload(bytes.Join([][]byte{sps, pps, idr[:30]}, nil), 100)
					first, second := bad, good
					winner = b
					if action == "intact then damaged" {
						first, second = good, bad
						winner = a
					}
					f.lease.samples <- rtps.Sample{Writer: a.GUID, Payload: first}
					f.lease.samples <- rtps.Sample{Writer: b.GUID, Payload: second}
					defer f.requireView(t, view)()
					f.checkSubscriptions(t, winner)
					if f.writer.frames != 1 || f.manager.probeBytes != 0 {
						t.Fatalf("frames=%d reserved=%d", f.writer.frames, f.manager.probeBytes)
					}
					return
				case "cancel", "timeout":
					if action == "cancel" {
						cancel()
					}
					if got := <-view; got.err == nil {
						t.Fatal("empty camera acquired")
					}
					f.checkSubscriptions(t)
					time.Sleep(firstFrameTimeout)
					f.checkSubscriptions(t)
					return
				}
				time.Sleep(time.Second)
				f.publish(winner, good)
				release := f.requireView(t, view)
				f.checkSubscriptions(t, winner)
				release()
				f.checkSubscriptions(t)
			})
		})
	}
}

func TestManagerReopenedH264ChecksEachWriter(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, _ := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	bad := bytes.Join([][]byte{sps, pps, idr[:30]}, nil)
	for _, order := range []string{"selected first", "alternate first", "selected wins"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, selected, alternate := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				old.Type, selected.Type, alternate.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				f.announce(old, selected)
				view := f.open(t.Context())
				time.Sleep(writerSilence)
				f.checkSubscriptions(t, old, selected)
				f.publish(selected, go2video.Payload(full, 1))
				f.requireView(t, view)()
				f.announce(selected, alternate)
				var out fakeWriter
				f.manager.newWriter = func(string) cameraWriter { return &out }
				// Hold the decoder long enough for both samples to arrive
				// before the result of the first validation is known.
				f.manager.h264Decoder = func() h264Decoder {
					return func(frame []byte) bool {
						time.Sleep(2 * time.Millisecond)
						return systemH264Decoder()(frame)
					}
				}
				reopen := f.open(t.Context())
				time.Sleep(writerSilence)
				f.checkSubscriptions(t, selected, alternate)
				first, second := selected, alternate
				if order == "selected wins" {
					first, second = alternate, selected
				}
				a := rtps.Sample{Writer: first.GUID, SN: 2, Payload: go2video.Payload(bad, 2)}
				b := rtps.Sample{Writer: second.GUID, SN: 2, Payload: go2video.Payload(full, 2)}
				if order == "alternate first" {
					a, b = b, a
				}
				f.lease.samples <- a
				f.lease.samples <- b
				defer f.requireView(t, reopen)()
				// The winner may be ready while the losing sample is
				// still in its two-millisecond decoder call.
				time.Sleep(2 * time.Millisecond)
				f.checkSubscriptions(t, second)
				if out.frames != 1 || !bytes.Equal(out.data, full) || f.manager.probeBytes != 0 {
					t.Fatalf("reopened frames=%d reserved=%d", out.frames, f.manager.probeBytes)
				}
			})
		})
	}
}

func TestManagerCancelledH264CheckDoesNotBlockImmediateRejoin(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, _ := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		old.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		f.publish(next, go2video.Payload(full, 1))
		f.requireView(t, view)()
		f.checkSubscriptions(t)
		var out fakeWriter
		f.manager.newWriter = func(string) cameraWriter { return &out }
		resume := make(chan struct{})
		f.manager.h264Decoder = func() h264Decoder {
			return func(frame []byte) bool {
				<-resume
				return systemH264Decoder()(frame)
			}
		}
		// Cancel both an in-flight check and a queued check. Neither may
		// write into the new view or take its only keyframe slot.
		for n := uint64(2); n <= 3; n++ {
			ctx, cancel := context.WithCancel(t.Context())
			check := f.open(ctx)
			f.checkSubscriptions(t, next)
			f.publish(next, go2video.Payload(full, n))
			cancel()
			if got := <-check; got.err != context.Canceled {
				t.Fatalf("cancel returned %v", got.err)
			}
			f.checkSubscriptions(t)
		}
		rejoin := f.open(t.Context())
		f.checkSubscriptions(t, next)
		f.publish(next, go2video.Payload(full, 4))
		close(resume)
		defer f.requireView(t, rejoin)()
		f.checkSubscriptions(t, next)
		if out.frames != 1 || !bytes.Equal(out.data, full) || f.manager.probeBytes != 0 {
			t.Fatalf("reopened frames=%d reserved=%d", out.frames, f.manager.probeBytes)
		}
	})
}

func TestManagerKeyframeAcrossTrialRotation(t *testing.T) {
	requireH264Decoder(t)
	sps, pps, idr, inter := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	bad := bytes.Join([][]byte{sps, pps, idr[:30]}, nil)
	for _, tc := range []struct {
		name                     string
		running, outgoing, split bool
	}{
		{"first wins", false, true, false},
		{"next wins", false, false, false},
		{"first wins during playback", true, true, false},
		{"next wins during playback", true, false, false},
		{"next keeps settings", false, false, true},
		{"next keeps settings during playback", true, false, true},
		{"first keeps settings", false, true, true},
		{"first keeps settings during playback", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, first, next := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				old.Type, first.Type, next.Type = TypeGo2FrontVideo, TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				f.announce(old, first, next)
				f.frame = go2video.Payload(full, 1)
				f.manager.h264Decoder = func() h264Decoder {
					return func(frame []byte) bool {
						time.Sleep(5 * time.Millisecond)
						return systemH264Decoder()(frame)
					}
				}
				view := f.open(t.Context())
				rotate := 9 * time.Second
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					rotate = 6500 * time.Millisecond
				}
				before := f.writer.frames
				a, b, winner := bad, full, next
				if tc.outgoing {
					a, b, winner = full, bad, first
				}
				start := time.Now()
				if tc.split {
					// Both trials are receiving dependent pictures. The
					// second sends settings before its ordinary turn.
					time.Sleep(writerSilence)
					for n := uint64(1); n <= 30; n++ {
						time.Sleep(100 * time.Millisecond)
						f.publish(first, go2video.Payload(inter, n))
						f.publish(next, go2video.Payload(inter, n))
					}
					f.checkSubscriptions(t, old, first, next)
				}
				time.Sleep(rotate - time.Since(start) - time.Millisecond)
				if tc.split {
					f.publish(winner, go2video.Payload(sps, 31))
					f.publish(winner, go2video.Payload(pps, 32))
					if tc.running {
						// Another validation can also span this turn.
						loser := first
						if tc.outgoing {
							loser = next
						}
						f.publish(loser, go2video.Payload(bad, 31))
					}
					time.Sleep(2 * time.Millisecond)
					f.publish(winner, go2video.Payload(idr, 33))
				} else {
					f.checkSubscriptions(t, old, first)
					f.publish(first, go2video.Payload(a, 31))
					time.Sleep(2 * time.Millisecond)
					f.publish(next, go2video.Payload(b, 33))
				}
				time.Sleep(20 * time.Millisecond)
				f.checkSubscriptions(t, winner)
				if !tc.running {
					defer f.requireView(t, view)()
				}
				if f.writer.frames != before+1 || !bytes.Equal(f.writer.data, full) || f.manager.probeBytes != 0 {
					t.Fatalf("new frames=%d reserved=%d", f.writer.frames-before, f.manager.probeBytes)
				}
			})
		})
	}
}
