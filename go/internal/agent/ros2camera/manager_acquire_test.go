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
