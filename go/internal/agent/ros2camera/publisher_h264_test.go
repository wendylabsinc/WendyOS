package ros2camera

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"testing"
	"testing/synctest"
	"time"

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
