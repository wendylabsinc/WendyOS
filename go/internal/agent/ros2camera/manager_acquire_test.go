package ros2camera

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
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
