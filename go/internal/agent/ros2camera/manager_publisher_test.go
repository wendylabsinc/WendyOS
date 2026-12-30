package ros2camera

import (
	"bytes"
	"context"
	"encoding/binary"
	"image/jpeg"
	"maps"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

type publisherFixture struct {
	manager      *Manager
	lease        *fakeDiscoveryLease
	writer       fakeWriter
	camera       Camera
	frame        []byte
	hideActivity bool
}

func imagePublisher(prefix byte) rtps.Endpoint {
	// A restarted participant can reuse the same writer entity ID.
	id := rtps.GUID{Prefix: rtps.GUIDPrefix{prefix}, EntityID: 0x103}
	return rtps.Endpoint{Topic: "rt/camera/compressed", Type: TypeCompressedImage, GUID: id}
}

func newPublisherFixture(t *testing.T, original rtps.Endpoint) *publisherFixture {
	t.Helper()
	f := &publisherFixture{lease: newFakeLease("lo")}
	m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, filepath.Join(t.TempDir(), "registry.json"), nil, nil)
	t.Cleanup(m.Shutdown)
	f.manager = m
	m.newWriter = func(string) cameraWriter {
		if f.writer.frames != 0 {
			t.Error("reopened the loopback writer while streaming")
		}
		return &f.writer
	}
	m.acquire = func(context.Context, rtps.Config) (discoveryLease, error) { return f.lease, nil }
	m.ensureParticipant("lo", 0, 0, "host:lo", "host", nil)
	f.announce(original)
	cameras := m.List()
	if len(cameras) != 1 {
		t.Fatalf("discovered cameras = %v", cameras)
	}
	f.camera = cameras[0]
	f.frame = compressedSample(testJPEG(t, 8, 6))
	return f
}

func compressedSample(data []byte) []byte {
	c := newCDRBuilder()
	c.header()
	c.str("jpeg")
	c.bytes(data)
	return c.b
}

func (f *publisherFixture) announce(endpoints ...rtps.Endpoint) {
	f.lease.mu.Lock()
	f.lease.endpoints = endpoints
	f.lease.mu.Unlock()
	f.lease.changed <- struct{}{}
	synctest.Wait()
}

// Like the DDS lease, only deliver samples for subscribed writers.
func (f *publisherFixture) publish(ep rtps.Endpoint, payload []byte) {
	f.lease.mu.Lock()
	// A topic reader may see traffic before applying the GUID filter.
	for i := range f.lease.endpoints {
		if !f.hideActivity && f.lease.endpoints[i].GUID == ep.GUID {
			f.lease.endpoints[i].LastData = time.Now()
		}
	}
	if f.lease.subs[ep.GUID] {
		f.lease.samples <- rtps.Sample{Writer: ep.GUID, Payload: payload}
	}
	f.lease.mu.Unlock()
	synctest.Wait()
}

func (f *publisherFixture) checkSubscriptions(t *testing.T, endpoints ...rtps.Endpoint) {
	t.Helper()
	synctest.Wait()
	want := make(map[rtps.GUID]bool, len(endpoints))
	for _, ep := range endpoints {
		want[ep.GUID] = true
	}
	f.lease.mu.Lock()
	defer f.lease.mu.Unlock()
	if !maps.Equal(f.lease.subs, want) {
		t.Fatalf("subscriptions = %v, want %v", f.lease.subs, want)
	}
}

type publisherView struct {
	camera  Camera
	release func()
	err     error
}

func (f *publisherFixture) open(ctx context.Context) <-chan publisherView {
	done := make(chan publisherView, 1)
	go func() {
		cam, release, err := f.manager.Acquire(ctx, f.camera.ID)
		done <- publisherView{cam, release, err}
	}()
	synctest.Wait()
	return done
}

func (f *publisherFixture) requireView(t *testing.T, done <-chan publisherView) func() {
	t.Helper()
	v := <-done
	if v.err != nil {
		t.Fatal(v.err)
	}
	if v.camera != f.camera {
		t.Fatalf("camera changed from %+v to %+v", f.camera, v.camera)
	}
	return v.release
}

func TestManagerRecoversFromSilentPublisher(t *testing.T) {
	for _, tc := range []struct {
		name        string
		openBefore  bool
		streaming   bool
		extraSilent bool
	}{
		{name: "open after restart"},
		{name: "waiting for first frame", openBefore: true},
		{name: "already streaming", openBefore: true, streaming: true},
		{name: "two silent publishers", extraSilent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(3)
				f := newPublisherFixture(t, old)
				var first <-chan publisherView
				if tc.openBefore {
					first = f.open(t.Context())
				}
				if tc.streaming {
					f.publish(old, f.frame)
					if f.writer.frames != 1 || len(first) != 1 {
						t.Fatal("original viewer never started streaming")
					}
				}

				// An abrupt stop leaves the old writer in discovery past the
				// first-frame timeout. No further discovery events are needed.
				time.Sleep(time.Second)
				if tc.extraSilent {
					f.announce(old, imagePublisher(2), next)
				} else {
					f.announce(old, next)
				}
				if !tc.openBefore {
					f.checkSubscriptions(t)
					first = f.open(t.Context())
				}
				before := f.writer.frames
				deadline := time.Now().Add(firstFrameTimeout)
				for f.writer.frames == before && time.Now().Before(deadline) {
					time.Sleep(100 * time.Millisecond)
					f.publish(next, f.frame)
				}
				releaseFirst := f.requireView(t, first)
				if f.writer.frames == before || !time.Now().Before(deadline) {
					t.Fatal("no replacement frame before timeout")
				}
				f.checkSubscriptions(t, next)

				releaseSecond := f.requireView(t, f.open(t.Context()))
				releaseFirst()
				time.Sleep(time.Second)
				f.publish(next, f.frame)
				if f.writer.frames != before+2 {
					t.Fatal("releasing one viewer interrupted the other")
				}
				releaseSecond()
				f.checkSubscriptions(t)
				time.Sleep(firstFrameTimeout)
				f.checkSubscriptions(t)
			})
		})
	}
}

func TestManagerKeepsHealthyPublisher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, other := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		first := f.open(t.Context())
		f.publish(old, f.frame)
		release := f.requireView(t, first)
		defer release()

		f.announce(other, old)
		for i := range 10 {
			time.Sleep(time.Second)
			if i == 5 {
				f.announce(old, other)
			}
			f.publish(other, f.frame)
			f.checkSubscriptions(t, old)
			if f.writer.frames != i+1 {
				t.Fatal("discovery disrupted the healthy publisher")
			}
			f.publish(old, f.frame)
		}

		// If the selected stream pauses long enough for a probe, a bad
		// candidate frame must not throttle its first frame back.
		time.Sleep(4 * time.Second)
		f.checkSubscriptions(t, old, other)
		f.publish(other, []byte("invalid CDR"))
		f.publish(old, f.frame)
		f.checkSubscriptions(t, old)
		if f.writer.frames != 12 {
			t.Fatal("the selected publisher did not resume immediately")
		}
	})
}

func TestManagerRecoversTablelessMJPEG(t *testing.T) {
	// UVC senders can omit the default Huffman tables. Strip the encoder's
	// DHT segment but leave the scan and the camera's bytes otherwise intact.
	data := testJPEG(t, 320, 240)
	dht := bytes.Index(data, []byte{0xff, 0xc4})
	if dht < 0 {
		t.Fatal("fixture has no Huffman tables")
	}
	end := dht + 2 + int(binary.BigEndian.Uint16(data[dht+2:]))
	data = append(bytes.Clone(data[:dht]), data[end:]...)
	if _, err := jpeg.Decode(bytes.NewReader(data)); err == nil {
		t.Fatal("fixture should require the receiver's default tables")
	}
	sample := compressedSample(data)
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		view := f.open(t.Context())
		f.publish(old, sample)
		defer f.requireView(t, view)()
		if f.writer.frames != 1 || !bytes.Equal(f.writer.data, data) {
			t.Fatal("selected publisher did not pass through the original frame")
		}
		f.announce(old, next)
		time.Sleep(6 * time.Second)
		f.checkSubscriptions(t, old, next)
		f.publish(next, sample)
		if f.writer.frames != 2 || !bytes.Equal(f.writer.data, data) {
			t.Fatal("replacement did not pass through the same MJPEG frame")
		}
		f.checkSubscriptions(t, next)
	})
}

func TestManagerBacksOffDamagedReplacement(t *testing.T) {
	// A small truncated sample can still advertise the maximum dimensions.
	data := testJPEG(t, 8, 6)
	sof := bytes.Index(data, []byte{0xff, 0xc0})
	if sof < 0 {
		t.Fatal("fixture has no baseline frame header")
	}
	binary.BigEndian.PutUint16(data[sof+5:], 2160)
	binary.BigEndian.PutUint16(data[sof+7:], 4096)
	bad := compressedSample(data[:len(data)-2])
	if frame, err := DecodeFrame(TypeCompressedImage, bad); err != nil || frame.Width != 4096 || frame.Height != 2160 {
		t.Fatalf("fixture needs a readable 4K header: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		old, next, other := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		other.Topic = "rt/other/compressed"
		f := newPublisherFixture(t, old)
		var neighbor fakeWriter
		f.manager.newWriter = func(path string) cameraWriter {
			if path == f.camera.Path {
				return &f.writer
			}
			return &neighbor
		}
		f.announce(old, next, other)
		f.manager.SetContainerConsumers([]string{"capture"})
		defer f.manager.SetContainerConsumers(nil)
		time.Sleep(4 * time.Second)
		f.checkSubscriptions(t, old, next, other)
		for range 3 {
			f.publish(next, bad)
			f.publish(other, f.frame)
			time.Sleep(minFrameInterval)
		}
		if f.writer.frames != 0 || neighbor.frames != 3 {
			t.Fatalf("replacement wrote %d frames, other camera wrote %d", f.writer.frames, neighbor.frames)
		}
		f.checkSubscriptions(t, old, other)
		time.Sleep(writerProbe)
		f.checkSubscriptions(t, old, next, other)
		f.publish(next, f.frame)
		f.checkSubscriptions(t, next, other)
		if f.writer.frames != 1 {
			t.Fatal("recovered replacement never reached the viewer")
		}
	})
}

func TestManagerSkipsBrokenPublisherWithoutDelayingNextProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, broken, next := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		view := f.open(t.Context())
		f.announce(old, broken, next)
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, broken)
		for range 3 {
			f.publish(broken, []byte("bad CDR"))
			time.Sleep(minFrameInterval)
		}
		f.checkSubscriptions(t, old)
		// A broken publisher should yield early. The next one has its
		// own failure budget and can recover from a single bad frame.
		time.Sleep(writerProbe - 3*minFrameInterval)
		f.checkSubscriptions(t, old, next)
		f.publish(next, []byte("bad CDR"))
		time.Sleep(minFrameInterval)
		f.publish(next, f.frame)
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, next)
	})
}

func TestManagerRejectsDamagedReplacementJPEG(t *testing.T) {
	// A readable header and end marker can surround a corrupt scan.
	data := testJPEG(t, 8, 6) // Same dimensions as the healthy publisher.
	scan := bytes.Index(data, []byte{0xff, 0xda})
	if scan < 0 {
		t.Fatal("test JPEG has no start of scan")
	}
	header := data[:scan+2+int(binary.BigEndian.Uint16(data[scan+2:]))]
	unknown := bytes.Clone(data)
	unknown[scan+5] = 99 // Component absent from the frame header.
	corrupt := bytes.Clone(data)
	copy(corrupt[len(header):], []byte{0xff, 0x00, 0xff, 0x00}) // Invalid Huffman code.
	oneByte := append(bytes.Clone(data[:len(header)+1]), 0xff, 0xd9)
	large := testJPEG(t, 320, 240)
	half := append(bytes.Clone(large[:len(header)+(len(large)-len(header))/2]), 0xff, 0xd9)
	for _, tc := range []struct {
		name      string
		damaged   []byte
		streaming bool
	}{
		{"original resumes", append(bytes.Clone(header), 0xff, 0xd9), true},
		{"waiting for replacement", header, false},
		{"unknown scan component", unknown, true},
		{"corrupt entropy", corrupt, true},
		{"one byte with end marker", oneByte, false},
		{"half scan with end marker", half, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := jpeg.DecodeConfig(bytes.NewReader(tc.damaged)); err != nil {
				t.Fatalf("test needs a readable JPEG header: %v", err)
			}
			if _, err := jpeg.Decode(bytes.NewReader(tc.damaged)); err == nil {
				t.Fatal("test needs an undecodable JPEG")
			}
			sample := compressedSample(tc.damaged)
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				f := newPublisherFixture(t, old)
				view := f.open(t.Context())
				if tc.streaming {
					f.publish(old, f.frame)
					time.Sleep(100 * time.Millisecond)
					f.publish(old, f.frame)
					defer f.requireView(t, view)()
				}
				f.announce(old, next)
				// Wait past the startup grace of the original's first burst.
				time.Sleep(6100 * time.Millisecond)
				f.checkSubscriptions(t, old, next)
				before := f.writer.frames
				f.publish(next, sample)
				if f.writer.frames != before || len(view) != 0 {
					t.Fatal("damaged replacement reached the loopback or opened a view")
				}
				f.checkSubscriptions(t, old, next)
				if tc.streaming {
					f.publish(old, f.frame)
					f.checkSubscriptions(t, old)
				} else {
					time.Sleep(100 * time.Millisecond)
					f.publish(next, f.frame)
					defer f.requireView(t, view)()
					f.checkSubscriptions(t, next)
				}
				if f.writer.frames != before+1 {
					t.Fatal("the first valid picture did not reach the viewer")
				}
				if _, err := jpeg.Decode(bytes.NewReader(f.writer.data)); err != nil {
					t.Fatalf("loopback output did not decode: %v", err)
				}
			})
		})
	}
}

func TestManagerCancelsPendingPublisherRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, incompatible, other := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		incompatible.Type = TypeImage
		f := newPublisherFixture(t, old)
		f.announce(old, incompatible, other)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := f.open(ctx)
		time.Sleep(4 * time.Second) // During the first probe of a matching writer.
		f.checkSubscriptions(t, old, other)
		f.publish(other, []byte("invalid CDR"))
		f.checkSubscriptions(t, old, other)
		if f.writer.frames != 0 || len(first) != 0 {
			t.Fatal("an undecodable frame opened the camera")
		}
		cancel()
		if got := <-first; got.err != context.Canceled {
			t.Fatalf("canceled viewer got %v", got.err)
		}
		f.checkSubscriptions(t)
		time.Sleep(firstFrameTimeout)
		f.checkSubscriptions(t)
	})
}

func TestManagerWaitsForSparsePublisher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		// A probe that closes and reopens every three seconds would miss
		// every picture from this publisher.
		time.Sleep(time.Second)
		f.publish(next, f.frame)
		time.Sleep(6 * time.Second)
		f.publish(next, f.frame)
		release := f.requireView(t, view)
		defer release()
		f.checkSubscriptions(t, next)
	})
}

func TestManagerKeepsLowRatePublisher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		view := f.open(t.Context())
		f.publish(old, f.frame)
		release := f.requireView(t, view)
		defer release()
		f.announce(old, next)
		for range 3 {
			time.Sleep(3500 * time.Millisecond)
			f.publish(next, f.frame)
			time.Sleep(500 * time.Millisecond)
			f.publish(old, f.frame)
			f.checkSubscriptions(t, old)
		}
		if f.writer.frames != 4 {
			t.Fatalf("wrote %d frames, want 4", f.writer.frames)
		}
	})
}

func TestManagerKeepsBurstyPublisherUntilItStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		backup := compressedSample(testJPEG(t, 16, 12))
		view := f.open(t.Context())
		f.publish(old, f.frame)
		defer f.requireView(t, view)()
		f.announce(old, next)

		// Two frames 100 ms apart every four seconds. A good backup is
		// available during each quiet period, including the first one.
		for i := range 3 {
			time.Sleep(100 * time.Millisecond)
			f.publish(old, f.frame)
			time.Sleep(3400 * time.Millisecond)
			f.publish(next, backup)
			f.checkSubscriptions(t, old)
			time.Sleep(500 * time.Millisecond)
			f.publish(old, f.frame)
			if f.writer.frames != 3+2*i || f.writer.width != 8 {
				t.Fatal("viewer lost the original camera between bursts")
			}
		}

		// A longer burst must retain the learned gap even after the
		// initial five-second allowance would have expired.
		for range 5 {
			time.Sleep(100 * time.Millisecond)
			f.publish(old, f.frame)
		}
		time.Sleep(6 * time.Second)
		f.publish(next, backup)
		f.checkSubscriptions(t, old)
		f.publish(old, f.frame)

		// The last six-second gap would double to twelve seconds. If the
		// original really stops, the idle limit must still allow takeover.
		time.Sleep(writerIdleLimit)
		f.checkSubscriptions(t, old, next)
		f.publish(next, backup)
		f.checkSubscriptions(t, next)
		if f.writer.width != 16 {
			t.Fatal("viewer did not receive the replacement frame")
		}
	})
}

func TestManagerForgetsOldPublisherGaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		view := f.open(t.Context())
		f.publish(old, f.frame)
		defer f.requireView(t, view)()
		time.Sleep(4 * time.Second)
		f.publish(old, f.frame)
		f.announce(old, next)

		// After sustained regular frames, a former long gap must no
		// longer delay recovery when the publisher stops.
		for range 10 {
			time.Sleep(time.Second)
			f.publish(old, f.frame)
		}
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		f.publish(next, f.frame)
		f.checkSubscriptions(t, next)
	})
}

func TestManagerPublisherChangesTopicDuringRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, backup := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		writers := map[string]*fakeWriter{}
		f.manager.newWriter = func(path string) cameraWriter {
			w := &fakeWriter{}
			writers[path] = w
			return w
		}
		f.manager.SetContainerConsumers([]string{"capture"})
		defer f.manager.SetContainerConsumers(nil)
		f.announce(old, backup)
		time.Sleep(4 * time.Second)
		f.checkSubscriptions(t, old, backup)
		// The old GUID is now on a different topic. Register it first, so
		// cleanup of the previous mapping must not remove its new owner.
		old.Topic = "rt/north/compressed"
		f.announce(old, backup)
		f.publish(old, f.frame)
		f.publish(backup, f.frame)
		f.checkSubscriptions(t, old, backup)
		if len(writers) != 2 {
			t.Fatalf("wrote %d camera feeds, want 2", len(writers))
		}
	})
}
