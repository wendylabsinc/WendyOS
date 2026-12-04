package mcusource

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
)

// fixedFrameClock places every stamped frame a fixed time before it arrived.
type fixedFrameClock struct {
	within time.Duration
	echoed bool

	mu       sync.Mutex
	brackets []sensorlink.ClockBracket
	periods  []time.Duration
}

func (c *fixedFrameClock) Bracketed(b sensorlink.ClockBracket) {
	c.mu.Lock()
	c.brackets = append(c.brackets, b)
	c.mu.Unlock()
}

func (c *fixedFrameClock) Place(tsUs uint64, arrival time.Time, period time.Duration) (time.Time, time.Duration, bool, bool) {
	c.mu.Lock()
	c.periods = append(c.periods, period)
	c.mu.Unlock()
	if tsUs == 0 {
		return arrival, 0, false, false
	}
	return arrival.Add(-time.Hour), c.within, c.echoed, true
}

type keptFrames struct {
	selectionCamera
	frames []ros2camera.Frame
	at     []time.Time
}

func (k *keptFrames) WriteFrame(f ros2camera.Frame) error {
	k.frames, k.at = append(k.frames, f), append(k.at, time.Now())
	return nil
}

// stampedTransport delivers one camera frame with the source time and number
// given.
type stampedTransport struct {
	pingingTransport
	tsUs uint64
	seq  uint32
}

func (tr *stampedTransport) Stream(context.Context, []uint32) (<-chan *sensorlink.SensorFrame, func() error, error) {
	frames := make(chan *sensorlink.SensorFrame, 1)
	frames <- &sensorlink.SensorFrame{ChannelID: 3, Seq: tr.seq, TsUs: tr.tsUs, Payload: []byte("jpeg")}
	close(frames)
	return frames, func() error { return nil }, nil
}

func cameraOnly(fps uint32) *sensorpb.SensorManifest {
	return &sensorpb.SensorManifest{Sensors: []*sensorpb.SensorDescriptor{{ChannelId: 3, Name: "cam",
		Format: &sensorpb.SensorDescriptor_Video{Video: &sensorpb.VideoFormat{Codec: sensorpb.VideoFormat_MJPEG, Width: 320, Height: 240, Fps: fps}}}}}
}

func streamOneCameraFrame(t *testing.T, tr *stampedTransport, clock FrameClock) (frame ros2camera.Frame, before, written time.Time) {
	t.Helper()
	node := &keptFrames{}
	s := NewSupervisor(zap.NewNop(), node, func(SensorPairing, string) (SensorTransport, error) { return tr, nil },
		func(string) ros2camera.CameraWriter { return node }, nil)
	if clock != nil {
		s.SetFrameClocks(func(time.Time) FrameClock { return clock })
	}
	before = time.Now()
	if _, err := s.streamOnce(context.Background(), SensorPairing{SourceAssetID: 1, Transport: "tcp"}, "source"); err != nil {
		t.Fatal(err)
	}
	if len(node.frames) != 1 {
		t.Fatalf("%d frames written to the camera's node, want 1", len(node.frames))
	}
	return node.frames[0], before, node.at[0]
}

func TestCameraFrameCarriesTheTimeItsSourceTookItAndItsNumberThere(t *testing.T) {
	clock := &fixedFrameClock{within: 3 * time.Millisecond, echoed: true}
	tr := &stampedTransport{tsUs: 5_000_000, seq: 41}
	tr.manifest = cameraOnly(10)
	frame, _, written := streamOneCameraFrame(t, tr, clock)
	if !frame.SourceTimed || frame.Captured.After(written.Add(-time.Hour)) {
		t.Fatalf("frame captured at %s (source timed: %v), want the time its clock placed it at, an hour before it arrived", frame.Captured, frame.SourceTimed)
	}
	if frame.CaptureUncertainty != 3*time.Millisecond || !frame.EchoPlaced {
		t.Fatalf("frame's time is known within %s (by an echo: %v), want what its clock said: 3ms by an echo", frame.CaptureUncertainty, frame.EchoPlaced)
	}
	if !frame.Sequenced || frame.Sequence != 41 || frame.FrameRate != 10 {
		t.Fatalf("frame number %d (known: %v) at %d frames a second, want 41 at the 10 its source declared", frame.Sequence, frame.Sequenced, frame.FrameRate)
	}
	if len(clock.periods) != 1 || clock.periods[0] != 100*time.Millisecond {
		t.Fatalf("the clock was told the frames are %v apart, want the 100ms of 10 frames a second", clock.periods)
	}
	// A camera has no generic sink beside it, and its clock still gets the
	// pings its source answered.
	if tr.bracketed == nil {
		t.Fatal("the transport was not told where its answered pings go")
	}
	tr.bracketed(sensorlink.ClockBracket{PeerRx: 7})
	if len(clock.brackets) != 1 || clock.brackets[0].PeerRx != 7 {
		t.Fatalf("the camera's clock has brackets %v", clock.brackets)
	}
}

func TestCameraFrameIsTimedByItsArrivalWithoutASourceTime(t *testing.T) {
	for name, tc := range map[string]struct {
		tsUs  uint64
		clock FrameClock
	}{
		"its source did not stamp it":    {0, &fixedFrameClock{}},
		"nothing places its source time": {5_000_000, nil},
	} {
		tr := &stampedTransport{tsUs: tc.tsUs}
		tr.manifest = cameraOnly(0)
		frame, before, written := streamOneCameraFrame(t, tr, tc.clock)
		if frame.SourceTimed || frame.Captured.Before(before) || frame.Captured.After(written) {
			t.Errorf("%s: captured at %s (source timed: %v), want its arrival between %s and %s", name, frame.Captured, frame.SourceTimed, before, written)
		}
		if frame.CaptureUncertainty != 0 || frame.EchoPlaced {
			t.Errorf("%s: a frame nothing placed says its time is known within %s (by an echo: %v)", name, frame.CaptureUncertainty, frame.EchoPlaced)
		}
		if tc.clock == nil && tr.bracketed != nil {
			t.Errorf("%s: the source is pinged although nothing takes its answers", name)
		}
	}
}
