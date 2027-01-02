package ros2camera

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
	"github.com/wendylabsinc/wendy/go/internal/testfixture/go2video"
)

func TestPrepareContainerExistingAppKeepsPublisher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, rear := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		rear.Topic = "rt/rear"
		f := newPublisherFixture(t, a)
		f.announce(a, b, rear)
		f.manager.SetContainerConsumers([]string{"existing"})
		defer f.manager.SetContainerConsumers(nil)
		view := f.open(t.Context())
		done := make(chan func(), 1)
		go func() { done <- f.manager.PrepareContainer(t.Context()) }()
		time.Sleep(800 * time.Millisecond)
		f.publish(b, f.frame)
		// The silent rear camera keeps the startup hold open.
		f.requireView(t, view)()
		if len(done) != 0 {
			t.Fatal("expected ongoing preparation")
		}
		time.Sleep(700 * time.Millisecond)
		f.publish(a, f.frame)
		release := <-done
		f.manager.SetContainerConsumers([]string{"existing", "new"})
		release()
		time.Sleep(4500 * time.Millisecond)
		f.publish(a, f.frame)
		if f.writer.frames != 3 {
			t.Fatalf("got %d pictures, want preview and both originals", f.writer.frames)
		}
	})
}

func TestPrepareContainerSelectedSettings(t *testing.T) {
	sps, pps, idr, inter := probeH264Stream(t)
	full := bytes.Join([][]byte{sps, pps, idr}, nil)
	other, _, _ := colorSequence(t)
	for _, mode := range []string{"split", "interleaved"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := imagePublisher(1), imagePublisher(2)
				a.Type, b.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, a)
				f.announce(a, b)
				view := f.open(t.Context())
				done := make(chan func(), 1)
				go func() { done <- f.manager.PrepareContainer(t.Context()) }()
				time.Sleep(690 * time.Millisecond)
				if mode == "interleaved" {
					f.manager.h264Decoder = func() h264Decoder { return func(data []byte) bool { return bytes.Equal(data, other) } }
					f.publish(b, go2video.Payload(other, 1))
				}
				time.Sleep(40 * time.Millisecond)
				f.publish(a, go2video.Payload(sps, 1))
				time.Sleep(time.Millisecond)
				f.publish(a, go2video.Payload(pps, 2))
				if mode == "interleaved" {
					time.Sleep(19 * time.Millisecond)
					f.publish(b, go2video.Payload(other, 2))
					time.Sleep(20 * time.Millisecond)
				} else if len(view) != 0 || len(done) != 0 {
					t.Fatal("settings signaled readiness")
				}
				f.publish(a, go2video.Payload(idr, 3))
				if !bytes.Equal(f.writer.data, full) || len(view) != 1 || len(done) != 1 {
					t.Fatal("original keyframe missing its own settings")
				}
				defer f.requireView(t, view)()
				defer (<-done)()
				time.Sleep(40 * time.Millisecond)
				f.publish(a, go2video.Payload(inter, 4))
				if !bytes.Equal(f.writer.data, inter) {
					t.Fatal("missing dependent picture")
				}
			})
		})
	}
}

func TestPrepareContainerDelayedSettings(t *testing.T) {
	sps, pps, idr, inter := probeH264Stream(t)
	good := bytes.Join([][]byte{sps, pps, idr}, nil)
	// A second parameter set ID and a slice referencing it. The injected
	// decoder checks which complete access unit is submitted for validation.
	other := []byte{0, 0, 1, 0x68, 0x58, 0x3c, 0x80, 0, 0, 1, 0x65, 0xb4, 0x10, 0x20}
	alternate := append(bytes.Clone(sps), other...)
	for _, mode := range []string{"split", "split after rejection", "older wins", "newer wins", "already promoted"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := imagePublisher(1), imagePublisher(2)
				a.Type, b.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, a)
				f.announce(a, b)
				view := f.open(t.Context())
				defer f.manager.PrepareContainer(t.Context())()
				valid := mode == "newer wins" || mode == "already promoted"
				f.manager.h264Decoder = func() h264Decoder {
					return func(data []byte) bool { return bytes.Equal(data, good) || valid && bytes.Equal(data, alternate) }
				}
				send := func(sn rtps.SequenceNumber, data []byte) {
					f.lease.samples <- rtps.Sample{Writer: b.GUID, SN: sn, Payload: go2video.Payload(data, uint64(sn))}
					synctest.Wait()
				}
				time.Sleep(990 * time.Millisecond)
				split := mode == "split" || mode == "split after rejection"
				busy := mode != "already promoted" && mode != "split after rejection"
				if busy {
					f.manager.probeSlot <- struct{}{}
				}
				if split {
					damaged := bytes.Clone(good)
					damaged[len(sps)+5] ^= 0x20
					send(11, damaged)
				} else {
					send(11, alternate)
				}
				time.Sleep(20 * time.Millisecond)
				synctest.Wait()
				if split {
					send(9, bytes.Join([][]byte{sps, pps}, nil))
					time.Sleep(time.Millisecond)
					send(10, idr)
				} else {
					send(10, good)
				}
				if busy {
					<-f.manager.probeSlot
				}
				synctest.Wait()
				defer f.requireView(t, view)()
				want := good
				if valid {
					want = alternate
				}
				if !bytes.Equal(f.writer.data, want) {
					t.Fatal("wrong keyframe won")
				}
				time.Sleep(40 * time.Millisecond)
				send(12, idr)
				if f.writer.frames != 2 || !bytes.Equal(f.writer.data, good) {
					t.Fatal("lost earlier settings needed for next keyframe")
				}
				time.Sleep(40 * time.Millisecond)
				send(13, inter)
				if !bytes.Equal(f.writer.data, inter) {
					t.Fatal("missing reference")
				}
			})
		})
	}
}

func TestPreviewSettingsBudget(t *testing.T) {
	var p h264Probe
	newest := bytes.Repeat([]byte{1}, camera.H264ParameterSetCacheBytes-2)
	if !p.remember(&p.sps, 0, newest, 11) {
		t.Fatal("initial settings")
	}
	p.pending = &h264Pending{preview: true, firstSN: 11}
	if p.remember(&p.sps, 0, []byte{2, 3, 4}, 9) {
		t.Fatal("exceeded settings budget")
	}
	if !p.remember(&p.sps, 0, []byte{2, 3}, 9) || p.size != camera.H264ParameterSetCacheBytes {
		t.Fatal("fallback did not share the settings budget")
	}
	if !bytes.Equal(p.sps[0].at(10), []byte{2, 3}) || !bytes.Equal(p.sps[0].at(11), newest) {
		t.Fatal("wrong settings for overlapping keyframes")
	}
	p.finishPreview(11, true)
	if p.size != len(newest) || !bytes.Equal(p.sps[0].at(12), newest) {
		t.Fatal("late settings displaced the winner")
	}
}
