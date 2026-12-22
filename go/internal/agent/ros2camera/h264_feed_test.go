package ros2camera

import (
	"bytes"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

func TestSharedH264WhileAppHoldsLoopback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, path, nil, nil)
		defer m.Shutdown()
		writer := &fakeWriter{}
		m.newWriter = func(string) cameraWriter { return writer }
		lease := newFakeLease("eth0")
		p := &participantState{participant: lease, graphKey: "host:eth0"}
		ep := rtps.Endpoint{Topic: "rt/frontvideostream", Type: TypeGo2FrontVideo, GUID: rtps.GUID{EntityID: 7}}
		lease.endpoints = []rtps.Endpoint{ep}
		m.syncEndpoints(p)
		m.SetContainerConsumers([]string{"mapper"})
		cam := m.List()[0]
		publish := func(seq int, resolution uint32) {
			c := newCDRBuilder()
			c.u64(uint64(seq))
			c.u32(resolution)
			c.bytes([]byte{0, 0, 1, 0x41, byte(seq)})
			m.handleSample(lease, rtps.Sample{Writer: ep.GUID, SN: rtps.SequenceNumber(seq), Payload: c.b})
			clear(c.b)
		}
		if ch, _ := m.SubscribeH264(cam.Path); ch != nil {
			t.Fatal("attached before a known H.264 frame")
		}
		publish(1, 360)
		_, release, err := m.Acquire(t.Context(), cam.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ch, _ := m.SubscribeH264("/dev/video129"); ch != nil {
			t.Fatal("attached to another node")
		}
		ch, stop := m.SubscribeH264(cam.Path)
		if ch == nil {
			t.Fatal("no feed for an acquired H.264 writer")
		}
		publish(2, 360) // Arrives within the loopback rate limit.
		time.Sleep(time.Second / 20)
		publish(3, 360)
		if writer.frames != 2 || len(ch) != 2 {
			t.Fatalf("app received %d, hub queued %d", writer.frames, len(ch))
		}
		for i := 2; i <= 3; i++ {
			f := <-ch
			if !bytes.Equal(f.Data, []byte{0, 0, 1, 0x41, byte(i)}) || f.Sequence != uint32(i) || !f.Sequenced || f.Captured.IsZero() {
				t.Fatalf("frame was lost or aliased: %+v", f)
			}
		}
		stop()
		if _, ok := <-ch; ok {
			t.Fatal("feed stayed open after cancellation")
		}
		ch, stopNext := m.SubscribeH264(cam.Path)
		stop() // late cleanup cannot detach a new viewer
		time.Sleep(time.Second / 20)
		publish(4, 360)
		if _, ok := <-ch; !ok {
			t.Fatal("late cancellation stopped a different feed")
		}
		time.Sleep(time.Second / 20)
		publish(5, 720)
		if _, ok := <-ch; ok {
			t.Fatal("new dimensions sent through existing decoder")
		}
		stopNext()

		ch, stop = m.SubscribeH264(cam.Path)
		for i := 0; i <= cap(ch); i++ {
			time.Sleep(time.Second / 20)
			publish(6+i, 720)
		}
		if writer.frames != 5+cap(ch) {
			t.Fatalf("slow viewer blocked mapper, %d app frames", writer.frames)
		}
		for range ch {
		} // overflow retires the subscriber
		stop()
		ch, stop = m.SubscribeH264(cam.Path)
		release()
		if !lease.subs[ep.GUID] {
			t.Fatal("viewer shut down app subscription")
		}
		lease.endpoints = nil
		m.syncEndpoints(p)
		if _, ok := <-ch; ok {
			t.Fatal("retained feed after publisher retirement")
		}
		stop()
	})
}
