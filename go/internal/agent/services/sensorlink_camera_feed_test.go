package services

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// recordingCameraWriter stands in for the v4l2loopback node writer.
type recordingCameraWriter struct {
	mu     sync.Mutex
	frames []ros2camera.Frame
	err    error
	closed bool
}

func (w *recordingCameraWriter) WriteFrame(f ros2camera.Frame) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frames = append(w.frames, f)
	return w.err
}

func (w *recordingCameraWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}

func receiveSensorFrame(t *testing.T, frames <-chan ros2camera.Frame) ros2camera.Frame {
	t.Helper()
	select {
	case f := <-frames:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("no frame reached the subscriber")
		return ros2camera.Frame{}
	}
}

func TestSensorFrameFeedTeesEveryFrameToTheNode(t *testing.T) {
	feed := NewSensorFrameFeed()
	node := &recordingCameraWriter{err: errors.New("no v4l2loopback")}
	writer := feed.WrapWriters(func(path string) ros2camera.CameraWriter {
		if path != "/dev/video96" {
			t.Errorf("writer opened for %q", path)
		}
		return node
	})("/dev/video96")
	frames, unsubscribe := feed.subscribe("/dev/video96")
	defer unsubscribe()

	err := writer.WriteFrame(ros2camera.Frame{Data: []byte("jpeg-1"), Codec: ros2camera.CodecMJPEG})
	if err == nil || err.Error() != "no v4l2loopback" {
		t.Errorf("WriteFrame error = %v, want the node writer's own error", err)
	}
	// The hub keeps its frames even when the node cannot be written.
	if got := receiveSensorFrame(t, frames); string(got.Data) != "jpeg-1" {
		t.Errorf("subscriber got %q", got.Data)
	}
	if len(node.frames) != 1 {
		t.Errorf("node writer saw %d frames, want 1", len(node.frames))
	}

	// A link that reconnects gets a new writer for the same node; the
	// subscriber's stream carries on across it.
	if err := writer.Close(); err != nil || !node.closed {
		t.Fatalf("Close = %v, node closed = %v", err, node.closed)
	}
	again := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })("/dev/video96")
	_ = again.WriteFrame(ros2camera.Frame{Data: []byte("jpeg-2"), Codec: ros2camera.CodecMJPEG})
	if got := receiveSensorFrame(t, frames); string(got.Data) != "jpeg-2" {
		t.Errorf("after reconnect subscriber got %q, want jpeg-2", got.Data)
	}

	// Frames for another node never cross over.
	other := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })("/dev/video97")
	_ = other.WriteFrame(ros2camera.Frame{Data: []byte("other"), Codec: ros2camera.CodecMJPEG})
	select {
	case f := <-frames:
		t.Errorf("subscriber of video96 got video97's frame %q", f.Data)
	default:
	}
}

// TestSensorFrameFeedNeverBlocksTheLink pins the property that keeps a slow
// encoder from stalling the SensorLink reader, which also feeds the node apps
// read: publish drops the subscriber's oldest frame instead of waiting, and
// hands out a copy the transport cannot overwrite.
func TestSensorFrameFeedNeverBlocksTheLink(t *testing.T) {
	feed := NewSensorFrameFeed()
	frames, unsubscribe := feed.subscribe("/dev/video96")
	defer unsubscribe()

	buf := []byte("frame-0")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < sensorFrameBuffer+3; i++ {
			buf[len(buf)-1] = byte('0' + i)
			feed.publish("/dev/video96", ros2camera.Frame{Data: buf})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on a subscriber that is not reading")
	}
	buf[len(buf)-1] = 'X' // the transport reuses its buffer

	var got []string
	for len(got) < sensorFrameBuffer {
		got = append(got, string(receiveSensorFrame(t, frames).Data))
	}
	want := []string{"frame-3", "frame-4", "frame-5", "frame-6"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("subscriber kept %v, want the newest %v, each its own copy", got, want)
	}
}

func TestSensorLinkKeyframeIntervalFromArrivals(t *testing.T) {
	const fast = time.Second / 30
	for _, tc := range []struct {
		name          string
		fps           uint32
		gaps          []time.Duration
		encoder, want string
	}{
		{"cold start", 0, nil, "x264enc", "key-int-max=15"},
		{"only one interval", 12, []time.Duration{time.Second}, "x264enc", "key-int-max=6"},
		{"one late frame", 30, []time.Duration{fast, fast, time.Second}, "x264enc", "key-int-max=15"},
		{"one early frame", 0, []time.Duration{time.Second, time.Second, fast}, "x264enc", "key-int-max=1"},
		{"after a stall", 0, []time.Duration{time.Second, time.Second, sensorFrameStall}, "x264enc", "key-int-max=15"},
		{"faster than declared", 8, []time.Duration{fast, fast, fast}, "x264enc", "key-int-max=4"},
		{"unstated at 60 Hz", 0, []time.Duration{fast / 2, fast / 2, fast / 2}, "x264enc", "key-int-max=15"},
		{"60 Hz", 60, []time.Duration{fast / 2, fast / 2, fast / 2}, "x264enc", "key-int-max=30"},
		{"10 Hz", 30, []time.Duration{time.Second / 10, time.Second / 10}, "x264enc", "key-int-max=5"},
		{"1 Hz", 0, []time.Duration{time.Second, time.Second}, "v4l2h264enc", `extra-controls="controls,h264_i_frame_period=1,video_gop_size=1"`},
	} {
		var arrivals sensorFrameArrivals
		now := time.Unix(1, 0)
		arrivals.observe(now)
		for _, gap := range tc.gaps {
			now = now.Add(gap)
			arrivals.observe(now)
		}
		layer, err := newDerivedLayer(derivedLayerConfig{
			format: videoCodecMJPEG, framerate: tc.fps,
			available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, tc.encoder: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		layer.observedFrameRate = func(context.Context) uint32 { return arrivals.frameRate() }
		if args := layer.pipelineArgs(pipelineShape{encode: true}); !slices.Contains(args, tc.want) {
			t.Errorf("%s: want %s in %v", tc.name, tc.want, args)
		}
	}
}

func TestSensorLinkKeyframeColdStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
		feed := NewSensorFrameFeed()
		queue := make(chan *videoFrame, 1)
		queue <- &videoFrame{}
		sample := sensorEncoderSample{queue: queue, offered: make(chan struct{}, 1)}
		write := func() {
			feed.publish(sensorLinkTestPath, frame)
			sample.notify()
		}
		write()
		start := time.Now()
		if got := feed.encoderRate(t.Context(), sensorLinkTestPath, sample); got != 1 || time.Since(start) != time.Second/2 {
			t.Fatalf("one picture: %d fps after %v", got, time.Since(start))
		}

		// A fresh camera's first gap can be much longer than subsequent gaps.
		feed = NewSensorFrameFeed()
		write()
		go func() {
			time.Sleep(350 * time.Millisecond)
			write()
			time.Sleep(time.Second / 30)
			write()
		}()
		if got := feed.encoderRate(t.Context(), sensorLinkTestPath, sample); got != 30 {
			t.Fatalf("one late frame set a fast camera to %d fps", got)
		}
	})
}

func TestSensorLinkKeyframeSampleAcrossWriters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
		frame.FrameRate = 30
		feed := NewSensorFrameFeed()
		open := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })
		first := open(sensorLinkTestPath)
		_ = first.WriteFrame(frame)
		queue := make(chan *videoFrame, 1)
		sample := sensorEncoderSample{queue: queue, offered: make(chan struct{}, 1)}
		rate := make(chan uint32, 1)
		go func() { rate <- feed.encoderRate(t.Context(), sensorLinkTestPath, sample) }()
		time.Sleep(100 * time.Millisecond)
		_ = first.Close()

		// The replacement's first picture arrives just before the old
		// deadline. It must get its own window to establish a fast rate.
		time.Sleep(380 * time.Millisecond)
		second := open(sensorLinkTestPath)
		_ = second.WriteFrame(frame)
		queue <- &videoFrame{}
		sample.notify()
		for range 2 {
			time.Sleep(time.Second / 30)
			_ = second.WriteFrame(frame)
			sample.notify()
		}
		if got := <-rate; got != 30 {
			t.Fatalf("replacement camera measured at %d fps, want 30", got)
		}
		_ = second.Close()
		<-queue

		// The writer can close before the hub delivers its only picture.
		// Cover delivery both before and after the sampler starts waiting.
		for _, delay := range []time.Duration{0, time.Second} {
			writer := open(sensorLinkTestPath)
			_ = writer.WriteFrame(frame)
			_ = writer.Close()
			offer := func() {
				queue <- &videoFrame{}
				sample.notify()
			}
			if delay == 0 {
				offer()
			} else {
				time.AfterFunc(delay, offer)
			}
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			got := feed.encoderRate(ctx, sensorLinkTestPath, sample)
			cancel()
			if got != 1 || time.Since(start) != delay+time.Second/2 {
				t.Fatalf("single picture delayed by %v: %d fps after %v", delay, got, time.Since(start))
			}
			<-queue
		}

		// If there is no replacement, only the capture owner can decide
		// when to give up. The half-second sample cannot start in the gap.
		sample.offered <- struct{}{} // leftover wake from a previous child
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if got := feed.encoderRate(ctx, sensorLinkTestPath, sample); got != 0 || ctx.Err() == nil {
			t.Fatalf("sampler returned %d fps before cancellation or reused old timing", got)
		}
	})
}

func TestSensorLinkKeyframeRateResetsWhenNodeIsReused(t *testing.T) {
	feed := NewSensorFrameFeed()
	open := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })
	first := open(sensorLinkTestPath)
	frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	frame.FrameRate = 30
	now := time.Now()
	for i := 3; i > 0; i-- {
		feed.publishAt(sensorLinkTestPath, frame, now.Add(-time.Duration(i)*time.Second))
	}
	if sent, _ := feed.framesAt(sensorLinkTestPath); sent.arrivals.frameRate() != 1 {
		t.Fatal("expected a slow camera before the node was reused")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// A new camera may advertise exactly the same format as its predecessor.
	second := open(sensorLinkTestPath)
	defer second.Close()
	if err := second.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	if sent, _ := feed.framesAt(sensorLinkTestPath); sent.arrivals.frameRate() != 0 || sent.framerate != 30 {
		t.Fatalf("new camera inherited a rate of %d fps, declared %d", sent.arrivals.frameRate(), sent.framerate)
	}
}

func TestSensorFrameFeedUnsubscribe(t *testing.T) {
	feed := NewSensorFrameFeed()
	_, unsubscribe := feed.subscribe("/dev/video96")
	unsubscribe()
	feed.publish("/dev/video96", ros2camera.Frame{Data: []byte("x")})
	if len(feed.subs) != 0 {
		t.Errorf("subscriptions left after unsubscribe: %v", feed.subs)
	}
}

func TestIsSensorLinkCameraPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/dev/video96":  true,
		"/dev/video127": true,
		"/dev/video95":  false, // below the MCU band
		"/dev/video128": false, // ROS 2 band
		"/dev/video4":   false,
		"/dev/video":    false,
		"ip:200":        false,
	} {
		if got := isSensorLinkCameraPath(path); got != want {
			t.Errorf("isSensorLinkCameraPath(%q) = %v, want %v", path, got, want)
		}
	}
}

// sensorLinkCapture is one capture of an MCU-band camera from a feed, run the
// way captureNode runs it for a hub.
type sensorLinkCapture struct {
	hub    *deviceHub
	feed   *SensorFrameFeed
	writer ros2camera.CameraWriter
	result chan error
	stop   func() error
}

const sensorLinkTestPath = "/dev/video96"

// captureSensorLinkFeed starts the capture once subscribe has attached the
// test's subscribers. Nothing is at sensorLinkTestPath on a test host, so a
// frame that reaches the hub came from the feed.
func captureSensorLinkFeed(t *testing.T, req *agentpb.StreamVideoRequest, subscribe func(h *deviceHub)) sensorLinkCapture {
	t.Helper()
	return NewSensorFrameFeed().captureForTest(t, req, subscribe)
}

func (feed *SensorFrameFeed) captureForTest(t *testing.T, req *agentpb.StreamVideoRequest, subscribe func(h *deviceHub)) sensorLinkCapture {
	t.Helper()
	svc := &VideoService{logger: zap.NewNop(), encoderIdleGrace: time.Second, sensorFrames: feed}
	h, cancelHub := newTestHub(t)
	t.Cleanup(cancelHub)
	h.sampleSeq = new(atomic.Uint64)
	subscribe(h)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- svc.captureLocalCamera(ctx, h.produceCaptured, sensorLinkTestPath, req, camera.TransportUnknown, "", h)
	}()
	var once sync.Once
	var err error
	stop := func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-result:
			case <-time.After(10 * time.Second):
				t.Error("the capture did not return after its ctx was cancelled")
			}
		})
		return err
	}
	t.Cleanup(func() { stop() }) //nolint:errcheck
	writer := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })(sensorLinkTestPath)
	return sensorLinkCapture{hub: h, feed: feed, writer: writer, result: result, stop: stop}
}

// send writes frames to the camera's node writer every 5 ms, as the link
// does, numbered from 1 in the order given and then again from the first.
func (c sensorLinkCapture) send(t *testing.T, frames ...ros2camera.Frame) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for n := uint32(0); ctx.Err() == nil; n++ {
			frame := frames[int(n)%len(frames)]
			if !frame.Sequenced {
				frame.Sequence, frame.Sequenced = n+1, true
			}
			_ = c.writer.WriteFrame(frame)
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

// write hands one frame to the capture, once the capture reads the feed.
func (c sensorLinkCapture) write(t *testing.T, frame ros2camera.Frame) {
	t.Helper()
	waitUntil(t, "the capture reads the feed", func() bool {
		c.feed.mu.Lock()
		defer c.feed.mu.Unlock()
		return len(c.feed.subs[sensorLinkTestPath]) > 0
	})
	_ = c.writer.WriteFrame(frame)
}

func (c sensorLinkCapture) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-c.result:
		c.result <- err
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the capture did not end")
		return nil
	}
}

func TestSensorLinkCamera_ItsFramesReachANativeSubscriberWholeAndNumbered(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	colors := []ros2camera.Frame{
		sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255}),
		sensorLinkColorFrame(t, color.RGBA{G: 240, A: 255}),
		sensorLinkColorFrame(t, color.RGBA{R: 120, G: 120, A: 255}),
	}
	var idNative, idPixels int
	var native, pixels chan *videoFrame
	capture := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
		idNative, native, _ = h.subscribeKind(nativeFrames)
		idPixels, pixels, _ = h.subscribePixels()
	})
	defer capture.hub.unsubscribe(idNative)
	defer capture.hub.unsubscribe(idPixels)
	capture.send(t, colors...)

	var last *videoFrame
	for n := 0; n < 12; n++ {
		frame := waitForFrame(t, native, "the camera's own JPEG frame")
		if frame.codec != videoCodecMJPEG || !frame.native || !frame.auAligned || !frame.sequenceValid {
			t.Fatalf("native subscriber got codec=%d native=%v auAligned=%v sequenced=%v, want the camera's whole JPEG frame with its number at the board",
				int32(frame.codec), frame.native, frame.auAligned, frame.sequenceValid)
		}
		if want := colors[int(frame.sequence-1)%len(colors)].Data; !bytes.Equal(frame.data, want) {
			t.Fatalf("frame %d reached the hub as %d bytes that are not the %d the board sent", frame.sequence, len(frame.data), len(want))
		}
		if last != nil && (frame.sampleID != last.sampleID+1 || frame.sequence <= last.sequence) {
			t.Fatalf("after frame %d (the board's %d) came frame %d (the board's %d); the hub numbers frames without a gap, in the board's order",
				last.sampleID, last.sequence, frame.sampleID, frame.sequence)
		}
		last = frame
	}
	if last.sampleID == 0 {
		t.Fatal("the hub gave the camera's frames no number")
	}
	// Pictures are the derived layer's, as for a JPEG webcam: the child that
	// decodes them is the only pipeline, and it reads the frames from the
	// agent, never the camera's node.
	if err := capture.hub.subscriberErr(idPixels); err != nil || len(pixels) != 0 {
		t.Fatalf("pixel subscriber: err=%v, %d frames from a child that wrote none", err, len(pixels))
	}
}

func TestSensorLinkCamera_IsCapturedThroughTheDerivedLayerLikeAJPEGWebcam(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	var idPixels int
	capture := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
		idPixels, _, _ = h.subscribePixels()
	})
	defer capture.hub.unsubscribe(idPixels)
	frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	frame.FrameRate = 15
	capture.send(t, frame)

	if launched := waitForLaunches(t, launchLog, 1); launched[0] != derivedPicturesOnly {
		t.Fatalf("child pipeline\n got %q\nwant %q", launched[0], derivedPicturesOnly)
	}
	// What the capture read off the frame is what the source says of the
	// camera from then on, without capturing it.
	svc := &VideoService{logger: zap.NewNop(), sensorFrames: capture.feed}
	own, declined, native := svc.ownFramesFor(sensorLinkTestPath, &agentpb.StreamVideoRequest{})
	if want := (ownFrames{codec: videoCodecMJPEG, width: 64, height: 48, framerate: 15}); own != want || declined != "" || !native {
		t.Fatalf("own frames = %+v (declined %q, native %v), want %+v", own, declined, native, want)
	}
}

func TestSensorFrameStamp_IsTheBoardsTimeWhenItWasPlacedAndTheArrivalOtherwise(t *testing.T) {
	now := time.Now()
	clock := producedClock{at: now, monotonicNs: 5_000_000_000}
	taken := now.Add(-80 * time.Millisecond)

	placed := sensorFrameStamp(ros2camera.Frame{Captured: taken, SourceTimed: true, Sequence: 7, Sequenced: true}, clock, now)
	if placed.wallNs != uint64(taken.UnixNano()) || placed.nativeClock != producedFrameClock || placed.nativeNs != 5_000_000_000-int64(80*time.Millisecond) {
		t.Errorf("a frame its board's clock placed is stamped %d on %s (%d ns), want the time it was taken, on the monotonic clock too",
			placed.wallNs, placed.nativeClock, placed.nativeNs)
	}
	if !capturedOnMonotonicClock(placed.nativeClock) {
		t.Error("a recording would time a placed frame by its receipt, not by when it was taken")
	}
	if placed.sequence != 7 || !placed.sequenceValid || !placed.native || !placed.auAligned {
		t.Errorf("stamp = %+v, want the board's number 7 on a whole native frame", placed)
	}
	if placed.placedWithinNanos != 0 || !placed.placedOneWay {
		t.Errorf("a frame placed without a clock echo is stamped as known within %dns (one way: %v)", placed.placedWithinNanos, placed.placedOneWay)
	}
	echoed := sensorFrameStamp(ros2camera.Frame{Captured: taken, SourceTimed: true, CaptureUncertainty: 3 * time.Millisecond, EchoPlaced: true}, clock, now)
	if echoed.placedWithinNanos != int64(3*time.Millisecond) || echoed.placedOneWay {
		t.Errorf("a frame a clock echo placed within 3ms is stamped as known within %dns (one way: %v)", echoed.placedWithinNanos, echoed.placedOneWay)
	}

	arrived := sensorFrameStamp(ros2camera.Frame{Captured: taken}, clock, now)
	if arrived.wallNs != uint64(taken.UnixNano()) || arrived.nativeClock != sensorLinkArrivalClock || capturedOnMonotonicClock(arrived.nativeClock) {
		t.Errorf("a frame nothing placed is stamped %d on %s, want its arrival and a clock that says so", arrived.wallNs, arrived.nativeClock)
	}
	if arrived.sequenceValid {
		t.Error("a frame without a number at its source is stamped with one")
	}
	if arrived.placedWithinNanos != 0 || arrived.placedOneWay {
		t.Errorf("a frame nothing placed is stamped as placed within %dns (one way: %v)", arrived.placedWithinNanos, arrived.placedOneWay)
	}
	untimed := sensorFrameStamp(ros2camera.Frame{}, clock, now)
	if untimed.wallNs != uint64(now.UnixNano()) || untimed.nativeClock != sensorLinkArrivalClock {
		t.Errorf("a frame that arrived with no time is stamped %d on %s, want now", untimed.wallNs, untimed.nativeClock)
	}
}

func TestSensorLinkCamera_AFramesCaptureTimeReachesTheHub(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	var id int
	var native chan *videoFrame
	capture := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
		id, native, _ = h.subscribeKind(nativeFrames)
	})
	defer capture.hub.unsubscribe(id)
	// The board took the first frame an hour ago by its own clock, as the
	// link's clock mapping placed it; the second arrived with no source time.
	taken := time.Now().Add(-time.Hour)
	arrived := time.Now().Add(-time.Minute)
	placed := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	placed.Captured, placed.SourceTimed, placed.Sequence, placed.Sequenced = taken, true, 1, true
	placed.CaptureUncertainty = 40 * time.Microsecond
	unplaced := sensorLinkColorFrame(t, color.RGBA{G: 240, A: 255})
	unplaced.Captured, unplaced.Sequence, unplaced.Sequenced = arrived, 2, true
	capture.send(t, placed, unplaced)

	seen := map[uint32]bool{}
	for len(seen) < 2 {
		frame := waitForFrame(t, native, "the camera's own JPEG frame")
		seen[frame.sequence] = true
		switch frame.sequence {
		case 1:
			if frame.tsNs != uint64(taken.UnixNano()) || frame.nativeClock != producedFrameClock {
				t.Fatalf("the frame the board's clock placed has capture time %d on %s, want %d on %s", frame.tsNs, frame.nativeClock, taken.UnixNano(), producedFrameClock)
			}
			if frame.placedWithinNanos != 40_000 || !frame.placedOneWay {
				t.Fatalf("the frame placed without a clock echo, within 40us, reaches the hub as known within %dns (one way: %v)", frame.placedWithinNanos, frame.placedOneWay)
			}
		case 2:
			if frame.tsNs != uint64(arrived.UnixNano()) || frame.nativeClock != sensorLinkArrivalClock {
				t.Fatalf("the frame nothing placed has capture time %d on %s, want its arrival %d on %s", frame.tsNs, frame.nativeClock, arrived.UnixNano(), sensorLinkArrivalClock)
			}
			if frame.placedWithinNanos != 0 || frame.placedOneWay {
				t.Fatalf("the frame nothing placed reaches the hub as placed within %dns (one way: %v)", frame.placedWithinNanos, frame.placedOneWay)
			}
		}
	}
}

func TestSensorLinkCamera_CaptureEndsOnSilenceOrAFormatChange(t *testing.T) {
	stall := sensorFrameStall
	sensorFrameStall = 100 * time.Millisecond
	t.Cleanup(func() { sensorFrameStall = stall })
	fakeGStreamer(t, 0, derivedLayerElements...)
	subscribeNative := func(h *deviceHub) { h.subscribeKind(nativeFrames) } //nolint:errcheck

	// A paired camera that sends nothing is reported, not waited on forever.
	silent := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, subscribeNative)
	if err := silent.ended(t); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "is not streaming") {
		t.Errorf("silent camera: err = %v", err)
	}

	changing := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, subscribeNative)
	frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	changing.write(t, frame)
	frame.Width, frame.Height = 640, 480
	changing.write(t, frame)
	if err := changing.ended(t); err == nil || !strings.Contains(err.Error(), "64x48 to 640x480") {
		t.Errorf("format change: err = %v", err)
	}

	stopping := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, subscribeNative)
	stopping.write(t, sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255}))
	if err := stopping.ended(t); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("a camera that went quiet mid-stream: err = %v", err)
	}
}

func TestSensorLinkCamera_Refusals(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	jpegFrame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	for name, tc := range map[string]struct {
		req  *agentpb.StreamVideoRequest
		code codes.Code
		why  string
	}{
		"raw frames":         {&agentpb.StreamVideoRequest{Codec: agentpb.VideoCodec_VIDEO_CODEC_RAW}, codes.FailedPrecondition, sensorLinkRawWhy},
		"another size":       {&agentpb.StreamVideoRequest{Width: 1280, Height: 720}, codes.InvalidArgument, "sends 64x48 and no other size"},
		"a stated framerate": {&agentpb.StreamVideoRequest{Framerate: 30}, codes.InvalidArgument, "omit the requested frame rate"},
	} {
		capture := captureSensorLinkFeed(t, tc.req, func(h *deviceHub) { h.subscribe() }) //nolint:errcheck
		capture.send(t, jpegFrame)
		if err := capture.ended(t); status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: err = %v, want %v naming %q", name, err, tc.code, tc.why)
		}
	}
	// Its own size, stated, is the size it sends.
	sized := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{Width: 64, Height: 48}, func(h *deviceHub) {})
	id, native, _ := sized.hub.subscribeKind(nativeFrames)
	defer sized.hub.unsubscribe(id)
	sized.send(t, jpegFrame)
	waitForFrame(t, native, "the camera's own JPEG frame at its own size")
}

// A board that sends H.264 is left to the sources that read its node, as
// before: no pass-through is built for it.
func TestSensorLinkCamera_AnH264BoardIsHandedOnToTheNodeSources(t *testing.T) {
	withJPEGSelectionCamera(t, jpegSelectionCamera{})
	feed := NewSensorFrameFeed()
	svc := &VideoService{logger: zap.NewNop(), sensorFrames: feed}
	v4l2 := &fakeV4L2{}
	svc.captureV4L2 = v4l2.capture
	h, cancelHub := newTestHub(t)
	defer cancelHub()
	id, _, _ := h.subscribe()
	defer h.unsubscribe(id)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			feed.publish(sensorLinkTestPath, ros2camera.Frame{Data: []byte{0, 0, 0, 1}, Width: 64, Height: 48, Codec: ros2camera.CodecH264})
			time.Sleep(5 * time.Millisecond)
		}
	}()
	waitUntil(t, "the feed has seen an H.264 frame", func() bool { _, known := feed.framesAt(sensorLinkTestPath); return known })
	if _, declined, native := svc.ownFramesFor(sensorLinkTestPath, &agentpb.StreamVideoRequest{}); native || !strings.Contains(declined, errSensorFeedNotJPEG.Error()) {
		t.Errorf("own frames of an H.264 board: declined %q, native %v; want it passed on with %q", declined, native, errSensorFeedNotJPEG)
	}
	whyNotNative, err := svc.captureNatively(ctx, localCamera{path: sensorLinkTestPath, req: &agentpb.StreamVideoRequest{}, sink: h, hub: h,
		sendDeciding: func(func()) func([]byte, frameTimestamp, agentpb.VideoCodec) bool { return h.produceCaptured }})
	if err != nil || !strings.HasPrefix(whyNotNative, "SensorLink JPEG: "+errSensorFeedNotJPEG.Error()+"; H.264: ") {
		t.Errorf("captureNatively = %q, %v; want the feed source to give way to the ones that read the node", whyNotNative, err)
	}
}

func TestSensorLinkFrames_AreStatedWithoutCapturing(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	feed := NewSensorFrameFeed()
	svc := &VideoService{logger: zap.NewNop(), sensorFrames: feed}
	ask := func(req *agentpb.StreamVideoRequest) (ownFrames, string, bool) {
		return svc.ownFramesFor(sensorLinkTestPath, req)
	}

	if _, declined, native := ask(&agentpb.StreamVideoRequest{}); !native || !strings.Contains(declined, "has sent no frame") {
		t.Errorf("before a frame: declined %q, native %v", declined, native)
	}
	// The board declared 800x600 at pairing and sends 64x48 pictures: the
	// picture's own header is what a node is declared with.
	frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
	frame.Width, frame.Height, frame.FrameRate = 800, 600, 12
	feed.publish(sensorLinkTestPath, frame)
	own, declined, native := ask(&agentpb.StreamVideoRequest{})
	if want := (ownFrames{codec: videoCodecMJPEG, width: 64, height: 48, framerate: 12}); own != want || declined != "" || !native {
		t.Errorf("own frames = %+v (declined %q, native %v), want %+v", own, declined, native, want)
	}
	if _, declined, native := ask(&agentpb.StreamVideoRequest{Width: 1280, Height: 720}); !native || !strings.Contains(declined, "sends 64x48 and no other size") {
		t.Errorf("at a size it does not send: declined %q, native %v", declined, native)
	}
	if own, declined, _ := ask(&agentpb.StreamVideoRequest{Width: 64, Height: 48}); declined != "" || own.width != 64 {
		t.Errorf("at its own size: %+v, declined %q", own, declined)
	}
	// A camera outside the MCU band is not this source's, and it says nothing
	// of it.
	withJPEGSelectionCamera(t, jpegSelectionCamera{})
	if _, declined, _ := svc.ownFramesFor("/dev/video4", &agentpb.StreamVideoRequest{}); strings.Contains(declined, "SensorLink") {
		t.Errorf("a webcam's own frames are declined with %q", declined)
	}
}

// TestSensorLinkCameraHubEncodesFromTheFeed is the end-to-end regression: a
// hub on an MCU-band path captures from the feed alone. No /dev/video96 exists
// on the test host, so a hub that opened the node could not deliver a frame.
func TestSensorLinkCameraHubEncodesFromTheFeed(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("GStreamer is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	feed := NewSensorFrameFeed()
	svc.SetSensorFrameFeed(feed)

	writer := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })("/dev/video96")
	frame := ros2camera.Frame{Data: sharedTestJPEG(t), Width: 64, Height: 48, Codec: ros2camera.CodecMJPEG}
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = writer.WriteFrame(frame)
			}
		}
	}()

	hub, id, frames, err := svc.joinHub(ctx, "/dev/video96", &agentpb.StreamVideoRequest{DeviceId: 96})
	if err != nil {
		t.Fatalf("joinHub: %v", err)
	}
	defer hub.unsubscribe(id)
	var encoded int
	for encoded < 3 {
		select {
		case f, ok := <-frames:
			if !ok {
				hub.mu.Lock()
				herr := hub.err
				hub.mu.Unlock()
				t.Fatalf("hub ended after %d frames: %v", encoded, herr)
			}
			if f.codec != agentpb.VideoCodec_VIDEO_CODEC_H264 || len(f.data) == 0 {
				t.Fatalf("hub frame codec %v, %d bytes", f.codec, len(f.data))
			}
			encoded++
		case <-ctx.Done():
			t.Fatalf("only %d encoded frames before the deadline", encoded)
		}
	}
}
