package mcusource_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mcusource"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink/sim"
	"go.uber.org/zap"
)

type timedWriter struct {
	mu     sync.Mutex
	frames []ros2camera.Frame
	at     []time.Time
}

func (w *timedWriter) WriteFrame(f ros2camera.Frame) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frames, w.at = append(w.frames, f), append(w.at, time.Now())
	return nil
}
func (w *timedWriter) Close() error { return nil }

// A simulated board stamps its frames on a clock that started with it, as a
// Wendy Lite's does, and the supervisor places them with the mapping the
// sensor bridge uses.
func TestSupervisorPlacesCameraFramesOnThisDevicesClock(t *testing.T) {
	const period = 10 * time.Millisecond
	boardTime := func(seq uint32) time.Duration { return 5*time.Second + time.Duration(seq)*period }
	for name, tc := range map[string]struct {
		tsUs        func(seq uint32) uint64
		sourceTimed bool
	}{
		"a board that stamps its frames": {func(seq uint32) uint64 { return uint64(boardTime(seq) / time.Microsecond) }, true},
		"a board that stamps none":       {func(uint32) uint64 { return 0 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			manifest := camManifest(1, "cam0")
			manifest.Sensors[0].GetVideo().Fps = uint32(time.Second / period)
			go sim.Serve(ctx, ln, sim.Options{Manifest: manifest, Frames: [][]byte{[]byte("jpg")}, FrameInterval: period, TsUs: tc.tsUs})

			w := &timedWriter{}
			sup := mcusource.NewSupervisor(zap.NewNop(), &fakeLoopback{}, func(_ mcusource.SensorPairing, addr string) (mcusource.SensorTransport, error) {
				return mcusource.NewTCPTransport(tcpDialer{}, addr), nil
			}, func(string) ros2camera.CameraWriter { return w }, noAudioLoop{})
			sup.SetFrameClocks(func(opened time.Time) mcusource.FrameClock { return ros2sensor.NewFrameClock(opened) })
			started := time.Now()
			rctx, rcancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer rcancel()
			_ = sup.RunPairing(rctx, mcusource.SensorPairing{SourceAssetID: 8, OrgID: 1}, ln.Addr().String())

			w.mu.Lock()
			defer w.mu.Unlock()
			if len(w.frames) < 5 {
				t.Fatalf("%d frames written, want several", len(w.frames))
			}
			var firstOffset time.Duration
			for i, frame := range w.frames {
				if frame.SourceTimed != tc.sourceTimed || frame.Captured.Before(started) || frame.Captured.After(w.at[i]) {
					t.Fatalf("frame %d captured at %s (source timed: %v), want source timed %v and no later than its arrival %s",
						i, frame.Captured, frame.SourceTimed, tc.sourceTimed, w.at[i])
				}
				if i > 0 && (!frame.Sequenced || frame.Sequence <= w.frames[i-1].Sequence) {
					t.Fatalf("frame %d has the source's number %d after %d", i, frame.Sequence, w.frames[i-1].Sequence)
				}
				if !tc.sourceTimed {
					continue
				}
				// What the board's time is moved by only ever follows a frame
				// that arrived sooner after it was taken, so no frame is placed
				// later against the board's clock than the first one was,
				// however late it arrived itself.
				offset := frame.Captured.Sub(started) - boardTime(frame.Sequence)
				if i == 0 {
					firstOffset = offset
				} else if offset > firstOffset {
					t.Fatalf("frame %d is placed %s later against the board's clock than the first frame", i, offset-firstOffset)
				}
			}
		})
	}
}
