package ros2camera

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
	"github.com/wendylabsinc/wendy/go/internal/testfixture/go2video"
)

func TestManagerAcquireAcrossPublisherReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, path, nil, nil)
		defer m.Shutdown()
		writer := &fakeWriter{}
		m.newWriter = func(string) cameraWriter { return writer }
		lease := newFakeLease("lo")
		p := &participantState{participant: lease, graphKey: "host:lo"}
		ep := rtps.Endpoint{Topic: "rt/front", Type: TypeCompressedImage}
		announce := func() {
			ep.GUID.EntityID++
			lease.endpoints = []rtps.Endpoint{ep}
			m.syncEndpoints(p)
		}
		announce()
		original := m.List()[0]

		type result struct {
			camera  Camera
			release func()
			err     error
		}
		acquire := func(ctx context.Context) <-chan result {
			done := make(chan result, 1)
			go func() {
				cam, release, err := m.Acquire(ctx, original.ID)
				done <- result{cam, release, err}
			}()
			synctest.Wait()
			return done
		}

		start := time.Now()
		first, second := acquire(t.Context()), acquire(t.Context())
		lease.endpoints = nil
		m.syncEndpoints(p)
		announce()
		time.Sleep(time.Second)
		if !lease.subs[ep.GUID] || len(first) != 0 || len(second) != 0 {
			t.Fatal("viewers did not wait for the replacement publisher's first frame")
		}
		c := newCDRBuilder()
		c.header()
		c.str("jpeg")
		c.bytes(testJPEG(t, 8, 6))
		m.handleSample(lease, rtps.Sample{Writer: ep.GUID, Payload: c.b})
		one, two := <-first, <-second
		for _, got := range []result{one, two} {
			if got.err != nil || time.Since(start) != time.Second {
				t.Fatalf("Acquire returned %v after %v, want success at the first frame", got.err, time.Since(start))
			}
			if got.camera.ID != original.ID || got.camera.StableID != original.StableID {
				t.Fatalf("camera identity changed from %+v to %+v", original, got.camera)
			}
		}
		one.release()

		// With one viewer still streaming, a new publisher needs a fresh frame.
		announce()
		start = time.Now()
		waiting := acquire(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		canceled := acquire(ctx)
		time.Sleep(time.Second)
		announce()

		// The publisher delivers its first frame and restarts again before
		// the woken viewers can take the lock. Force that ordering here.
		m.mu.Lock()
		state := m.cameras[original.ID]
		close(state.ready)
		state.readyClosed = true
		m.closeWriterLocked(state)
		m.mu.Unlock()
		synctest.Wait()
		if len(waiting) != 0 || len(canceled) != 0 {
			t.Fatal("a viewer opened the replacement before it produced a frame")
		}
		cancel()
		if got := <-canceled; got.err != context.Canceled {
			t.Fatalf("canceled viewer got %v", got.err)
		}
		if got := <-waiting; got.err == nil || time.Since(start) != firstFrameTimeout {
			t.Fatalf("viewer without a frame got %v after %v, want original timeout", got.err, time.Since(start))
		}
		two.release()
		if len(lease.subs) != 0 || writer.frames != 1 {
			t.Fatalf("subscriptions = %v, written frames = %d", lease.subs, writer.frames)
		}
	})
}

func TestPrepareContainerFirstFrameAndHandoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, path, nil, nil)
		defer m.Shutdown()
		if m.PrepareContainer(t.Context()) != nil {
			t.Fatal("no publishers should require no preparation")
		}
		writer := &fakeWriter{}
		m.newWriter = func(string) cameraWriter { return writer }
		lease := newFakeLease("lo")
		ep := rtps.Endpoint{Topic: "rt/front", Type: TypeImage, GUID: rtps.GUID{EntityID: 1}}
		m.registerEndpoint(&participantState{participant: lease, graphKey: "host:lo"}, ep)
		cam := m.cameras[m.List()[0].ID]
		start := make(chan func(), 1)
		go func() { start <- m.PrepareContainer(t.Context()) }()
		synctest.Wait()
		if !lease.subs[ep.GUID] || len(start) != 0 {
			t.Fatal("discovery alone must not release the container")
		}
		// A lifecycle sync during preparation still sees no running consumer.
		m.SetContainerConsumers(nil)
		m.handleSample(lease, rtps.Sample{Writer: ep.GUID, Payload: floatImageSample(32, 24, 128, false, make([]float32, 32*24))})
		release := <-start
		if writer.frames != 1 || !cam.readyClosed || cam.writer == nil {
			t.Fatal("entrypoint released before the first loopback write")
		}
		second := m.PrepareContainer(t.Context())
		second() // A concurrent start failed.
		if !cam.readyClosed || !lease.subs[ep.GUID] {
			t.Fatal("failed start interrupted another start")
		}
		m.SetContainerConsumers([]string{"reader"})
		release()
		if !cam.readyClosed || cam.writer == nil || cam.viewRefs != 0 || !lease.subs[ep.GUID] {
			t.Fatal("handoff dropped the writer or leaked a reference")
		}
		m.SetContainerConsumers(nil)
		if cam.writer != nil || cam.readyClosed || lease.subs[ep.GUID] {
			t.Fatal("writer still held after the last consumer stopped")
		}
	})
}

func TestPrepareContainerSilentCamerasShareDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, path, nil, nil)
		defer m.Shutdown()
		lease := newFakeLease("lo")
		p := &participantState{participant: lease, graphKey: "host:lo"}
		for i, topic := range []string{"rt/front", "rt/rear"} {
			m.registerEndpoint(p, rtps.Endpoint{Topic: topic, Type: TypeImage, GUID: rtps.GUID{EntityID: uint32(i + 1)}})
		}
		start := time.Now()
		done := make(chan func(), 1)
		go func() { done <- m.PrepareContainer(t.Context()) }()
		synctest.Wait()
		lease.mu.Lock()
		n := len(lease.subs)
		lease.mu.Unlock()
		if n != 2 {
			t.Fatalf("want two concurrent subscriptions, got %d", n)
		}
		release := <-done
		release()
		if elapsed := time.Since(start); elapsed != 2*time.Second || len(lease.subs) != 0 {
			t.Fatalf("silent camera preparation took %v and left %d subscriptions", elapsed, len(lease.subs))
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start = time.Now()
		release = m.PrepareContainer(ctx)
		release()
		if time.Since(start) != 0 || len(lease.subs) != 0 {
			t.Fatal("cancellation did not release subscriptions immediately")
		}
	})
}

func TestPrepareContainerLiveReplacement(t *testing.T) {
	for _, viewer := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			old, live := imagePublisher(1), imagePublisher(2)
			f := newPublisherFixture(t, old)
			f.announce(old, live)
			var waiting <-chan publisherView
			if viewer {
				waiting = f.open(t.Context())
			}
			start := time.Now()
			done := make(chan func(), 1)
			go func() { done <- f.manager.PrepareContainer(t.Context()) }()
			synctest.Wait()
			for len(done) == 0 && time.Since(start) < 2*time.Second {
				time.Sleep(100 * time.Millisecond)
				f.publish(live, f.frame)
			}
			release := <-done
			if f.writer.frames == 0 || time.Since(start) >= 2*time.Second {
				t.Fatalf("viewer=%v: stale writer delayed live camera, frames=%d elapsed=%v", viewer, f.writer.frames, time.Since(start))
			}
			if waiting != nil {
				f.requireView(t, waiting)()
			}
			f.manager.SetContainerConsumers([]string{"app"})
			release()
			f.checkSubscriptions(t, live)
			f.manager.SetContainerConsumers(nil)
			f.checkSubscriptions(t)
		})
	}
}

func TestPrepareContainerKeepsSparseBackupAcrossTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, live := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		f.hideActivity = true
		f.announce(old, live)
		start := time.Now()
		release := f.manager.PrepareContainer(t.Context())
		if time.Since(start) != 2*time.Second {
			t.Fatal("silent camera did not use the shared deadline")
		}
		f.manager.SetContainerConsumers(nil)
		f.checkSubscriptions(t, old, live)
		time.Sleep(time.Second)
		f.manager.SetContainerConsumers([]string{"app"})
		release()
		// If handoff reset recovery, the first backup trial would be at
		// 6s. The next picture 12s later would miss the app's retry window.
		time.Sleep(2500 * time.Millisecond)
		f.publish(live, f.frame)
		if f.writer.frames != 1 {
			t.Fatal("lost the sparse backup picture after handoff")
		}
		f.manager.SetContainerConsumers(nil)
		f.checkSubscriptions(t)
	})
}

type pendingFrameWriter struct {
	fakeWriter
	started, resume chan struct{}
}

func (w *pendingFrameWriter) WriteFrame(frame Frame) error {
	close(w.started)
	<-w.resume
	return w.fakeWriter.WriteFrame(frame)
}

type notifyingLease struct {
	*fakeDiscoveryLease
	subscribed chan struct{}
}

func (l *notifyingLease) Subscribe(ep rtps.Endpoint) error {
	err := l.fakeDiscoveryLease.Subscribe(ep)
	select {
	case <-l.subscribed:
	default:
		close(l.subscribed)
	}
	return err
}

func TestPrepareContainerCancellationDuringWrite(t *testing.T) {
	m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, filepath.Join(t.TempDir(), "registry.json"), nil, nil)
	defer m.Shutdown()
	ep := imagePublisher(1)
	lease := &notifyingLease{newFakeLease("lo"), make(chan struct{})}
	writer := &pendingFrameWriter{started: make(chan struct{}), resume: make(chan struct{})}
	m.newWriter = func(string) cameraWriter { return writer }
	m.registerEndpoint(&participantState{participant: lease, graphKey: "host:lo"}, ep)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan func(), 1)
	go func() { done <- m.PrepareContainer(ctx) }()
	select {
	case <-lease.subscribed:
	case <-time.After(3 * time.Second):
		t.Fatal("camera never subscribed")
	}
	written := make(chan struct{})
	payload := compressedSample(testJPEG(t, 8, 6))
	go func() {
		defer close(written)
		m.handleSample(lease, rtps.Sample{Writer: ep.GUID, Payload: payload})
	}()
	select {
	case <-writer.started:
	case <-time.After(3 * time.Second):
		close(writer.resume)
		t.Fatal("writer never started")
	}
	// Expire the wait with a write in flight. A timer alone cannot prove
	// that the call returned independently of a slow write.
	cancel()
	select {
	case release := <-done:
		close(writer.resume)
		<-written
		// A different app can take over while the canceled start unwinds.
		m.SetContainerConsumers([]string{"other"})
		release()
	case <-time.After(time.Second):
		close(writer.resume)
		<-written
		t.Fatal("startup waited for a blocked loopback write")
	}
	cam := m.cameras[m.List()[0].ID]
	if writer.frames != 1 || !cam.readyClosed || cam.writer != writer || cam.viewRefs != 0 {
		t.Fatal("lost the in-flight frame during handoff")
	}
	m.SetContainerConsumers(nil)
}

func TestPrepareContainerPreservesPublisherTurns(t *testing.T) {
	// Each picture falls inside its writer's original turn, but after
	// that turn would have ended if startup had advanced the rotation.
	for _, tc := range []struct {
		name          string
		writers, live int
		at            time.Duration
		viewer        bool
	}{
		{"two backups", 3, 2, 8600 * time.Millisecond, true},
		{"three backups", 4, 2, 6 * time.Second, true},
		{"no viewer", 4, 2, 6 * time.Second, false},
		{"last backup", 4, 4, 13600 * time.Millisecond, true},
		{"four backups", 5, 3, 8400 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var writers []rtps.Endpoint
				for i := 1; i <= tc.writers; i++ {
					writers = append(writers, imagePublisher(byte(i)))
				}
				f := newPublisherFixture(t, writers[0])
				f.announce(writers...)
				start := time.Now()
				var view <-chan publisherView
				if tc.viewer {
					view = f.open(t.Context())
					time.Sleep(100 * time.Millisecond)
				}
				release := f.manager.PrepareContainer(t.Context())
				f.manager.SetContainerConsumers([]string{"app"})
				release()
				time.Sleep(tc.at - time.Since(start))
				f.publish(writers[tc.live-1], f.frame)
				if f.writer.frames != 1 {
					t.Fatalf("missed writer %d at %v", tc.live, tc.at)
				}
				if view != nil {
					f.requireView(t, view)()
				}
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
			})
		})
	}
}

func TestPrepareContainerListensToBothBackups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, stale, live := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		f.hideActivity = true
		f.announce(old, stale, live)
		done := make(chan func(), 1)
		go func() { done <- f.manager.PrepareContainer(t.Context()) }()
		time.Sleep(800 * time.Millisecond)
		synctest.Wait()
		f.checkSubscriptions(t, old, stale, live)
		f.publish(live, f.frame)
		if len(done) != 1 || f.writer.frames != 1 {
			t.Fatal("startup missed a live backup without activity hints")
		}
		f.manager.SetContainerConsumers([]string{"app"})
		(<-done)()
		f.checkSubscriptions(t, live)
		f.manager.SetContainerConsumers(nil)
		f.checkSubscriptions(t)
	})
}

func TestPrepareContainerEarlyReaderKeepsItsScheduledTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, other, live, last := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
		f := newPublisherFixture(t, old)
		f.announce(old, other, live, last)
		view := f.open(t.Context())
		done := make(chan func(), 1)
		go func() { done <- f.manager.PrepareContainer(t.Context()) }()
		time.Sleep(100 * time.Millisecond)
		f.publish(live, f.frame) // Activity hint before the reader opens.
		release := <-done
		f.checkSubscriptions(t, old, live)
		f.manager.SetContainerConsumers([]string{"app"})
		release()
		// During normal selection the early reader is still eligible for
		// the first turn. Its next frame precedes the second turn.
		time.Sleep(4 * time.Second)
		f.publish(live, f.frame)
		f.requireView(t, view)()
		f.manager.SetContainerConsumers(nil)
		f.checkSubscriptions(t)
	})
}

func TestPrepareContainerFirstTurnWithoutActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, live := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		f.hideActivity = true
		f.announce(old, live, imagePublisher(3), imagePublisher(4))
		done := make(chan func(), 1)
		go func() { done <- f.manager.PrepareContainer(t.Context()) }()
		time.Sleep(800 * time.Millisecond)
		synctest.Wait()
		f.publish(live, f.frame)
		if len(done) != 1 || f.writer.frames != 1 {
			t.Fatal("startup skipped the first scheduled backup without activity hints")
		}
		(<-done)()
		f.checkSubscriptions(t)
	})
}

func TestPrepareContainerDiscoveryAfterGrace(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		live     int
		join, at time.Duration
	}{
		{"first turn", false, 1, 4 * time.Second, 5 * time.Second},
		{"second turn", false, 2, 4 * time.Second, 8 * time.Second},
		{"canceled start", true, 1, 4 * time.Second, 5 * time.Second},
		{"later announcement", false, 2, 10 * time.Second, 11600 * time.Millisecond},
		{"no announcement", false, 1, 0, 9100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writers := []rtps.Endpoint{imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)}
				f := newPublisherFixture(t, writers[0])
				f.announce(writers[:3]...)
				start := time.Now()
				view := f.open(t.Context())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(time.Second, cancel)
				}
				release := f.manager.PrepareContainer(ctx)
				if !tc.cancel {
					f.manager.SetContainerConsumers([]string{"app"})
				}
				release()

				// Keep both backups listening while they fit. A fourth writer
				// must leave the scheduled reader its original window.
				if tc.join != 0 {
					time.Sleep(tc.join - time.Since(start))
					f.announce(writers...)
				}
				time.Sleep(tc.at - time.Since(start))
				f.publish(writers[tc.live], f.frame)
				f.requireView(t, view)()
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
			})
		})
	}
}

func TestPrepareContainerEarlyDamage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		count  int
		badMS  []int
		goodMS int
	}{
		{"rejections", 2, []int{800, 900, 3100}, 3300},
		{"rate limit", 3, []int{2990}, 3010},
		{"rotating readers", 4, []int{900, 2000, 3100}, 4200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writers := []rtps.Endpoint{imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)}
				f := newPublisherFixture(t, writers[0])
				f.hideActivity = true
				f.announce(writers[:tc.count]...)
				start := time.Now()
				view := f.open(t.Context())
				go func() {
					release := f.manager.PrepareContainer(t.Context())
					f.manager.SetContainerConsumers([]string{"app"})
					release()
				}()
				synctest.Wait()
				publish := func(ms int, sample []byte) {
					time.Sleep(time.Duration(ms)*time.Millisecond - time.Since(start))
					synctest.Wait()
					f.publish(writers[1], sample)
				}
				bad := compressedSample([]byte{0xff, 0xd8})
				for _, ms := range tc.badMS {
					publish(ms, bad)
				}
				publish(tc.goodMS, f.frame)
				f.requireView(t, view)()
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
			})
		})
	}
}

// The first scheduled reader can leave early, either by disappearing
// or by exhausting its allowance of damaged frames.
func TestPrepareContainerEarlyTurnChange(t *testing.T) {
	for _, tc := range []string{"replacement", "rejection", "rate limit"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, first, live := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				f := newPublisherFixture(t, old)
				f.announce(old, first, live)
				start := time.Now()
				view := f.open(t.Context())
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				f.manager.PrepareContainer(ctx)()
				at := func(ms int) {
					time.Sleep(time.Duration(ms)*time.Millisecond - time.Since(start))
					synctest.Wait()
				}
				if tc == "replacement" {
					at(3200)
					f.announce(old, live, imagePublisher(4))
					at(4000)
					f.announce(old, live, imagePublisher(4), imagePublisher(5))
					at(5200)
				} else {
					bad := compressedSample([]byte{0xff, 0xd8})
					for _, ms := range []int{3100, 3200, 3300} {
						at(ms)
						f.publish(first, bad)
						if tc == "rejection" && ms < 3300 {
							f.publish(live, bad)
						}
					}
					// The third rejection moves the next turn to 3.5 s.
					if tc == "rejection" {
						at(3600)
						f.publish(live, bad)
						at(3700)
					} else {
						at(3490)
						f.publish(live, bad)
						at(3510)
					}
				}
				f.publish(live, f.frame)
				f.requireView(t, view)()
				f.checkSubscriptions(t)
			})
		})
	}
}

func TestPrepareContainerPendingPreview(t *testing.T) {
	for _, tc := range []string{"busy decoder", "late rejection", "late write refusal", "keyframe"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live := imagePublisher(1), imagePublisher(2)
				if tc == "keyframe" {
					old.Type, live.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				}
				f := newPublisherFixture(t, old)
				f.announce(old, live)
				view := f.open(t.Context())
				release := f.manager.PrepareContainer(t.Context())
				f.manager.SetContainerConsumers([]string{"app"})
				release()
				// The picture passes header inspection and fails full decode.
				pic := testJPEG(t, 8, 6)
				pic[bytes.Index(pic, []byte{0xff, 0xc0})+12] = 3
				bad, good := compressedSample(pic), f.frame
				if tc == "late write refusal" {
					w := &formatRejectingWriter{fakeWriter: &f.writer}
					f.manager.newWriter = func(string) cameraWriter { return w }
					bad = compressedSample(testJPEG(t, 16, 12))
				}
				if tc == "keyframe" {
					sps, pps, idr, _ := probeH264Stream(t)
					full := bytes.Join([][]byte{sps, pps, idr}, nil)
					bad = go2video.Payload(append(bytes.Clone(full), 1), 1)
					good = go2video.Payload(full, 2)
					f.manager.h264Decoder = func() h264Decoder {
						return func(data []byte) bool { return bytes.Equal(data, full) }
					}
				}
				time.Sleep(990 * time.Millisecond)
				f.manager.probeSlot <- struct{}{}
				f.publish(live, bad)
				time.Sleep(20 * time.Millisecond)
				synctest.Wait()
				if tc == "late rejection" || tc == "late write refusal" {
					<-f.manager.probeSlot
					synctest.Wait()
					for range 2 {
						time.Sleep(100 * time.Millisecond)
						f.publish(live, bad)
					}
					time.Sleep(100 * time.Millisecond)
					f.publish(live, good)
				} else {
					f.publish(live, good)
					<-f.manager.probeSlot
				}
				f.requireView(t, view)()
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
				if f.writer.frames != 1 || f.manager.probeBytes != 0 {
					t.Fatalf("frames = %d, reserved bytes = %d", f.writer.frames, f.manager.probeBytes)
				}
			})
		})
	}
}

func TestPrepareContainerH264Handoff(t *testing.T) {
	key, ref, dep := colorSequence(t)
	for _, tc := range []string{"fragmented keyframe", "queued reference", "later reference", "damaged second keyframe", "canceled start"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live := imagePublisher(1), imagePublisher(2)
				old.Type, live.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, old)
				var out h264Recorder
				f.manager.newWriter = func(string) cameraWriter { return &out }
				f.manager.h264Decoder = func() h264Decoder {
					return func(data []byte) bool { return bytes.Equal(data, key) }
				}
				f.announce(old, live)
				view := f.open(t.Context())
				start := time.Now()
				if tc == "canceled start" {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					f.manager.PrepareContainer(ctx)()
				} else {
					release := f.manager.PrepareContainer(t.Context())
					f.manager.SetContainerConsumers([]string{"app"})
					release()
				}
				send := func(sn rtps.SequenceNumber, data []byte) {
					f.lease.samples <- rtps.Sample{Writer: live.GUID, SN: sn, Payload: go2video.Payload(data, uint64(sn))}
					synctest.Wait()
				}
				time.Sleep(2990*time.Millisecond - time.Since(start))
				f.checkSubscriptions(t, old, live)
				f.manager.probeSlot <- struct{}{}
				first, second := key, key
				if tc == "fragmented keyframe" {
					first = key[:len(key)-40]
				}
				if tc == "damaged second keyframe" || tc == "canceled start" {
					second = key[:len(key)-40]
				}
				send(9, first)
				time.Sleep(40 * time.Millisecond)
				synctest.Wait()
				if tc == "fragmented keyframe" {
					// The small dependent picture finishes ahead of the
					// last fragment of the first scheduled keyframe.
					send(11, ref)
					time.Sleep(time.Millisecond)
				}
				send(10, second)
				if tc == "queued reference" {
					send(11, ref)
				}
				if out.Len() != 0 {
					t.Fatal("unverified picture reached the loopback")
				}
				<-f.manager.probeSlot
				synctest.Wait()
				if tc == "later reference" || tc == "damaged second keyframe" || tc == "canceled start" {
					time.Sleep(40 * time.Millisecond)
					send(11, ref)
				}
				time.Sleep(40 * time.Millisecond)
				send(12, dep)
				f.requireView(t, view)()
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
				want := key
				if tc == "queued reference" || tc == "later reference" {
					want = bytes.Join([][]byte{key, ref, dep}, nil)
				}
				// A validated preview may have been written first.
				if !bytes.Equal(out.Bytes(), want) && !(len(want) > len(key) && bytes.Equal(out.Bytes(), bytes.Join([][]byte{key, want}, nil))) {
					t.Fatalf("unexpected picture sequence, wrote %d bytes", out.Len())
				}
				if f.manager.probeBytes != 0 {
					t.Fatalf("still holding %d bytes", f.manager.probeBytes)
				}
			})
		})
	}
}

// Use small pictures with the capacity of full transport buffers.
// No decoder work should start before the shared slot becomes free.
func TestPrepareContainerLeavesRoomForScheduledFrame(t *testing.T) {
	for _, readers := range []string{"one reader", "two readers"} {
		t.Run(readers, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live := imagePublisher(1), imagePublisher(2)
				f := newPublisherFixture(t, old)
				a, b, c := imagePublisher(3), imagePublisher(4), imagePublisher(5)
				d, e, g := imagePublisher(6), imagePublisher(7), imagePublisher(8)
				a.Topic, b.Topic, c.Topic = "rt/left", "rt/left", "rt/left"
				d.Topic, e.Topic, g.Topic = "rt/right", "rt/right", "rt/right"
				f.announce(old, a, d)
				f.announce(old, live, a, b, c, d, e, g)
				view := f.open(t.Context())
				release := f.manager.PrepareContainer(t.Context())
				f.manager.SetContainerConsumers([]string{"app"})
				release()
				time.Sleep(990 * time.Millisecond)
				f.manager.probeSlot <- struct{}{}
				pic := testJPEG(t, 8, 6)
				pic[bytes.Index(pic, []byte{0xff, 0xc0})+12] = 3
				const size = 16 << 20
				buf := make([]byte, size)
				bad := buf[:copy(buf, compressedSample(pic))]
				for _, ep := range []rtps.Endpoint{b, c, e, g} {
					f.publish(ep, bad)
				}
				if f.manager.probeBytes != 3*size {
					t.Fatalf("previews reserved %d bytes", f.manager.probeBytes)
				}
				time.Sleep(40 * time.Millisecond)
				synctest.Wait()
				if readers == "two readers" {
					// A second scheduled camera needs space even after another
					// scheduled frame has used the full reservation.
					f.publish(e, bad)
					if f.manager.probeBytes != maxProbeBytes {
						t.Fatalf("first scheduled frame missing: %d", f.manager.probeBytes)
					}
				}
				good := make([]byte, len(f.frame), size)
				copy(good, f.frame)
				f.publish(live, good)
				if f.manager.probeBytes != maxProbeBytes {
					t.Fatalf("scheduled picture missing, reserved %d bytes", f.manager.probeBytes)
				}
				<-f.manager.probeSlot
				f.requireView(t, view)()
				f.manager.SetContainerConsumers(nil)
				f.checkSubscriptions(t)
				if f.writer.frames != 1 || f.manager.probeBytes != 0 {
					t.Fatalf("frames=%d reserved=%d", f.writer.frames, f.manager.probeBytes)
				}
			})
		})
	}
}

func TestPrepareContainerPreservesSelectedWriter(t *testing.T) {
	for _, mode := range []string{"start", "cancel", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := imagePublisher(1), imagePublisher(2)
				f := newPublisherFixture(t, a)
				f.announce(a, b)
				view := f.open(t.Context())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := func(ctx context.Context) <-chan func() {
					done := make(chan func(), 1)
					go func() { done <- f.manager.PrepareContainer(ctx) }()
					synctest.Wait()
					return done
				}
				ready := start(ctx)
				time.Sleep(650 * time.Millisecond)
				if mode != "start" {
					original := ready
					if mode == "overlap" {
						ready = start(t.Context())
					}
					cancel()
					(<-original)()
				}
				time.Sleep(150 * time.Millisecond)
				f.publish(b, compressedSample(testJPEG(t, 16, 12)))
				if mode != "cancel" {
					if len(ready) == 0 || f.writer.frames != 1 {
						t.Fatal("missed startup picture")
					}
					f.manager.SetContainerConsumers([]string{"app"})
					(<-ready)()
				} else if f.writer.frames != 1 {
					t.Fatal("cancellation lost the viewer's backup picture")
				}
				before := f.writer.frames
				time.Sleep(700 * time.Millisecond)
				f.publish(a, f.frame)
				defer f.requireView(t, view)()
				// A preview cannot establish the selected writer's cadence.
				// Its second picture still gets the full six seconds.
				time.Sleep(3100 * time.Millisecond)
				f.publish(b, compressedSample(testJPEG(t, 16, 12)))
				time.Sleep(1900 * time.Millisecond)
				f.publish(a, f.frame)
				if f.writer.frames != before+2 || !bytes.Equal(f.writer.data, testJPEG(t, 8, 6)) {
					t.Fatal("startup displaced selected publisher")
				}
				f.manager.SetContainerConsumers(nil)
			})
		})
	}
}

func TestPrepareContainerReorderedKeyframes(t *testing.T) {
	key, ref, dep := colorSequence(t)
	for _, mode := range []string{"failed", "pending", "valid", "queued reference"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := imagePublisher(1), imagePublisher(2)
				a.Type, b.Type = TypeGo2FrontVideo, TypeGo2FrontVideo
				f := newPublisherFixture(t, a)
				var out h264Recorder
				f.manager.newWriter = func(string) cameraWriter { return &out }
				f.announce(a, b)
				view := f.open(t.Context())
				release := f.manager.PrepareContainer(t.Context())
				f.manager.SetContainerConsumers([]string{"app"})
				release()
				defer f.manager.SetContainerConsumers(nil)
				newer := append(bytes.Clone(key), 0)
				f.manager.h264Decoder = func() h264Decoder {
					return func(data []byte) bool {
						return bytes.Equal(data, key) || (mode == "valid" || mode == "queued reference") && bytes.Equal(data, newer)
					}
				}
				send := func(sn rtps.SequenceNumber, data []byte) {
					f.lease.samples <- rtps.Sample{Writer: b.GUID, SN: sn, Payload: go2video.Payload(data, uint64(sn))}
					synctest.Wait()
				}
				time.Sleep(990 * time.Millisecond)
				if mode != "failed" {
					f.manager.probeSlot <- struct{}{}
				}
				send(11, newer)
				time.Sleep(20 * time.Millisecond)
				synctest.Wait()
				send(10, key)
				if mode == "queued reference" {
					time.Sleep(20 * time.Millisecond)
					send(12, ref)
				}
				if mode != "failed" {
					<-f.manager.probeSlot
				}
				synctest.Wait()
				defer f.requireView(t, view)()
				want := key
				if mode == "valid" {
					want = newer
				}
				if mode == "queued reference" {
					time.Sleep(40 * time.Millisecond)
					send(13, dep)
					want = bytes.Join([][]byte{newer, ref, dep}, nil)
				}
				if !bytes.Equal(out.Bytes(), want) || f.manager.probeBytes != 0 {
					t.Fatalf("wrote %d bytes, want %d, reserved %d", out.Len(), len(want), f.manager.probeBytes)
				}
			})
		})
	}
}

type rejoiningWriter struct {
	fakeWriter
	started, resume chan struct{}
	calls           int
	refuseFirst     bool
}

func (w *rejoiningWriter) WriteFrame(frame Frame) error {
	w.calls++
	if w.calls == 1 {
		close(w.started)
		<-w.resume
	}
	// Only the last two failures belong to the replacement.
	if w.calls <= 3 && (w.calls != 1 || w.refuseFirst) {
		return errors.New("frame refused")
	}
	return w.fakeWriter.WriteFrame(frame)
}

func TestPrepareContainerPublisherRejoinsDuringWrite(t *testing.T) {
	for _, mode := range []string{"accepted", "refused"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b, c := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				f := newPublisherFixture(t, a)
				f.announce(a, b, c)
				w := &rejoiningWriter{started: make(chan struct{}), resume: make(chan struct{}), refuseFirst: mode == "refused"}
				f.manager.newWriter = func(string) cameraWriter { return w }
				view := f.open(t.Context())
				done := make(chan func(), 1)
				go func() { done <- f.manager.PrepareContainer(t.Context()) }()
				time.Sleep(800 * time.Millisecond)
				f.publish(b, compressedSample(testJPEG(t, 16, 12)))
				<-w.started
				// The surviving backup keeps the preview window open.
				f.announce(a, c)
				f.checkSubscriptions(t, a, c)
				f.announce(a, b, c)
				f.checkSubscriptions(t, a, b, c)
				close(w.resume)
				synctest.Wait()
				if len(done) != 0 || len(view) != 0 {
					t.Fatal("obsolete write signaled readiness")
				}
				for range 3 {
					time.Sleep(100 * time.Millisecond)
					f.publish(b, f.frame)
				}
				defer (<-done)()
				defer f.requireView(t, view)()
				if w.calls != 4 || !bytes.Equal(w.data, testJPEG(t, 8, 6)) {
					t.Fatal("missing replacement picture")
				}
			})
		})
	}
}
