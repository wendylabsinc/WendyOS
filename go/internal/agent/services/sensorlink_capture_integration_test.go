package services

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The media job traces this test and its real GStreamer child processes to
// reject any open of /dev/video96. The node is deliberately absent. Only the
// hardware node writer is substituted; feed, producer, hub and codecs are real.
func TestSensorLinkSubscribersDecodeWithoutOpeningLoopback(t *testing.T) {
	launch, err := exec.LookPath("gst-launch-1.0")
	if err != nil {
		if os.Getenv("WENDY_GSTREAMER_REQUIRED") == "1" {
			t.Fatal(err)
		}
		t.Skip("GStreamer is not installed")
	}
	const cameraPath = "/dev/video96"
	if _, err := os.Lstat(cameraPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture requires an absent %s, got %v", cameraPath, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	service := NewVideoService(ctx, zap.NewNop(), nil)
	defer service.Shutdown()
	feed := NewSensorFrameFeed()
	service.SetSensorFrameFeed(feed)
	node := &recordingCameraWriter{err: os.ErrNotExist}
	writer := feed.WrapWriters(func(string) ros2camera.CameraWriter { return node })(cameraPath)
	defer writer.Close()
	first, firstID, firstFrames, err := service.getOrCreateHub(ctx, cameraPath, &agentpb.StreamVideoRequest{DeviceId: 96}, hubHolderStreamClient)
	if err != nil {
		t.Fatal(err)
	}
	defer first.unsubscribe(firstID)
	second, secondID, secondFrames, err := service.getOrCreateHub(ctx, cameraPath, &agentpb.StreamVideoRequest{DeviceId: 96}, hubHolderStreamClient)
	if err != nil {
		t.Fatal(err)
	}
	defer second.unsubscribe(secondID)
	if first != second || firstID == secondID {
		t.Fatal("two SensorLink viewers did not share one producer hub")
	}
	// An incompatible viewer cannot start another producer or disrupt the two
	// established consumers while the source is publishing real encoded video.
	_, _, _, err = service.getOrCreateHub(ctx, cameraPath, &agentpb.StreamVideoRequest{DeviceId: 96, Width: 1280, Height: 720}, hubHolderStreamClient)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("incompatible viewer error = %v", err)
	}
	frames := []ros2camera.Frame{sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255}), sensorLinkColorFrame(t, color.RGBA{G: 240, A: 255})}
	var phase atomic.Int32
	publisherCtx, stopPublisher := context.WithCancel(ctx)
	publisherDone := make(chan struct{})
	defer func() { stopPublisher(); <-publisherDone }()
	go func() {
		defer close(publisherDone)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-publisherCtx.Done():
				return
			case <-ticker.C:
				_ = writer.WriteFrame(frames[phase.Load()])
			}
		}
	}()
	var initial [2][]byte
	for len(annexBKeyframeStarts(initial[0])) < 4 || len(annexBKeyframeStarts(initial[1])) < 4 {
		select {
		case frame, ok := <-firstFrames:
			initial[0] = appendSensorLinkEncoded(t, first, initial[0], frame, ok)
		case frame, ok := <-secondFrames:
			initial[1] = appendSensorLinkEncoded(t, second, initial[1], frame, ok)
		case <-ctx.Done():
			t.Fatal("SensorLink subscribers did not receive decodable frames before deadline")
		}
	}
	for _, stream := range initial {
		assertSensorLinkDecodedColor(t, ctx, launch, stream, 0)
	}
	first.unsubscribe(firstID)
	if second.ctx.Err() != nil {
		t.Fatal("unsubscribing one viewer stopped the remaining viewer")
	}
	phase.Store(1)
	var after []byte
	for len(annexBKeyframeStarts(after)) < 5 {
		select {
		case frame, ok := <-secondFrames:
			after = appendSensorLinkEncoded(t, second, after, frame, ok)
		case <-ctx.Done():
			t.Fatal("remaining SensorLink subscriber stopped receiving fresh frames")
		}
	}
	assertSensorLinkDecodedColor(t, ctx, launch, after, 1)
	second.unsubscribe(secondID)
	select {
	case <-second.done:
	case <-time.After(3 * time.Second):
		t.Fatal("last viewer did not stop the encoder and unsubscribe from the feed")
	}
	feed.mu.Lock()
	subscriberCount := len(feed.subs[cameraPath])
	feed.mu.Unlock()
	if subscriberCount != 0 {
		t.Fatalf("capture retained %d feed subscribers after teardown", subscriberCount)
	}
}

func TestSensorLinkLateViewerKeyframeInterval(t *testing.T) {
	launch, available, skip := derivedTestGStreamer(t)
	if enc, err := derivedLayerEncoder(available); err != nil || enc.element != "x264enc" {
		skip("this test measures the x264enc keyframe interval")
	}
	t.Run("full resolution at 1 Hz retains color", func(t *testing.T) {
		const width, height = 2048, 1536
		frame := ros2camera.Frame{
			Data: redGreenJPEG(t, width, height), Width: width, Height: height,
			Codec: ros2camera.CodecMJPEG, FrameRate: 30,
		}
		feed := NewSensorFrameFeed()
		now := time.Now()
		for i := 4; i > 0; i-- {
			feed.publishAt(sensorLinkTestPath, frame, now.Add(-time.Duration(i)*time.Second))
		}
		var nativeID int
		var native chan *videoFrame
		capture := feed.captureForTest(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
			nativeID, native, _ = h.subscribeKind(nativeFrames)
		})
		capture.write(t, frame)
		waitForFrame(t, native, "the native JPEG")
		id, viewer, err := capture.hub.subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer capture.hub.unsubscribe(id)
		capture.hub.unsubscribe(nativeID)
		waitUntil(t, "the encoder takes frames", func() bool {
			layer := capture.hub.derived.Load()
			return layer != nil && layer.feeding.Load()
		})
		// Once x264 exhausts its initial bit budget it can still emit valid,
		// independently decodable keyframes whose pixels are all gray.
		var last *videoFrame
		for i := range 96 {
			feed.publishAt(sensorLinkTestPath, frame, now.Add(time.Duration(i+1)*time.Second))
			last = waitForFrame(t, viewer, "an H.264 keyframe")
		}
		if !h264RecoveryPoint(last.data) {
			t.Fatal("late viewer cannot start on the last frame")
		}
		pixels, stderr, err := decodeH264ToRGB(t.Context(), launch, nil, last.data)
		if err != nil || len(pixels) != width*height*3 {
			t.Fatalf("decoding full-resolution keyframe: bytes=%d err=%v stderr=%s", len(pixels), err, stderr)
		}
		if err := redGreenMismatch(pixels, width, height); err != nil {
			t.Fatal(err)
		}
	})
	reconnect := func(t *testing.T, disconnectAgain bool) {
		t.Helper()
		var nativeID int
		var native chan *videoFrame
		capture := captureSensorLinkFeed(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
			nativeID, native, _ = h.subscribeKind(nativeFrames)
		})
		hub, feed := capture.hub, capture.feed
		defer hub.unsubscribe(nativeID)
		frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
		frame.FrameRate = 30
		capture.write(t, frame)
		waitForFrame(t, native, "native JPEG")
		if err := capture.writer.Close(); err != nil {
			t.Fatal(err)
		}

		// The native reader keeps the hub alive. Let the first viewer
		// trigger rate sampling (or a premature launch) between writers.
		join := func() chan *videoFrame {
			t.Helper()
			id, viewer, err := hub.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { hub.unsubscribe(id) })
			return viewer
		}
		first := join()
		waitUntil(t, "the encoder accepts frames", func() bool {
			layer := hub.derived.Load()
			return layer != nil && layer.feeding.Load()
		})
		open := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })
		capture.writer = open(sensorLinkTestPath)
		next := time.After(time.Second)
		capture.write(t, frame)
		if disconnectAgain {
			// A new writer may disconnect after a single picture. The
			// encoder must deliver that picture without another write.
			if err := capture.writer.Close(); err != nil {
				t.Fatal(err)
			}
			capture.writer = open(sensorLinkTestPath)
		}
		defer capture.writer.Close()
		returned := waitForFrame(t, native, "initial JPEG after reconnect")
		encoded := waitForFrame(t, first, "initial H.264 frame")
		if encoded.sampleID != returned.sampleID || !h264RecoveryPoint(encoded.data) {
			t.Fatalf("want independent sample %d after reconnect, got sample %d", returned.sampleID, encoded.sampleID)
		}

		late := join()
		<-next
		capture.write(t, frame)
		jpeg := waitForFrame(t, native, "second JPEG")
		got := waitForFrame(t, late, "H.264 frame for the late viewer")
		if got.sampleID != jpeg.sampleID {
			t.Fatalf("late viewer got sample %d, want the next JPEG's sample %d", got.sampleID, jpeg.sampleID)
		}
		if !h264RecoveryPoint(got.data) {
			t.Fatalf("late viewer's first frame after reconnect (sample %d) lacks an SPS, PPS or IDR", got.sampleID)
		}
	}
	t.Run("30 fps reconnect at 1 Hz", func(t *testing.T) { reconnect(t, false) })
	t.Run("one picture per reconnect", func(t *testing.T) { reconnect(t, true) })
	for _, tc := range []struct {
		name   string
		fps    uint32
		period time.Duration
		prior  int
		want   int
	}{
		{"cold at 1 Hz", 0, time.Second, 0, 1},
		{"unstated at 1 Hz", 0, time.Second, 4, 1},
		{"30 fps at 1 Hz", 30, time.Second, 4, 1},
		{"unstated at 30 Hz", 0, time.Second / 30, 4, 15},
		{"30 fps at 30 Hz", 30, time.Second / 30, 4, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			feed := NewSensorFrameFeed()
			frame := sensorLinkColorFrame(t, color.RGBA{R: 240, A: 255})
			frame.FrameRate = tc.fps
			// A camera can start before or alongside its first viewer.
			now := time.Now()
			for i := tc.prior; i > 0; i-- {
				feed.publishAt(sensorLinkTestPath, frame, now.Add(-time.Duration(i)*tc.period))
			}
			var nativeID int
			var native chan *videoFrame
			capture := feed.captureForTest(t, &agentpb.StreamVideoRequest{}, func(h *deviceHub) {
				nativeID, native, _ = h.subscribeKind(nativeFrames)
			})
			capture.write(t, frame)
			waitForFrame(t, native, "the native JPEG")
			hub := capture.hub
			id, first, err := hub.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			hub.unsubscribe(nativeID)
			waitUntil(t, "the encoder takes frames", func() bool {
				layer := hub.derived.Load()
				return layer != nil && layer.feeding.Load()
			})
			now = time.Now()
			keyframe := func(viewer chan *videoFrame) bool {
				t.Helper()
				now = now.Add(tc.period)
				feed.publishAt(sensorLinkTestPath, frame, now)
				return h264RecoveryPoint(waitForFrame(t, viewer, "an H.264 access unit").data)
			}
			if !keyframe(first) {
				t.Fatal("first access unit lacks an SPS, PPS or IDR")
			}
			// Join just after an IDR, when the wait for the next one is longest.
			lateID, late, err := hub.subscribe()
			if err != nil {
				t.Fatal(err)
			}
			defer hub.unsubscribe(lateID)
			hub.unsubscribe(id)
			for i := 1; i <= 2*tc.want; i++ {
				if got, want := keyframe(late), i%tc.want == 0; got != want {
					t.Fatalf("late viewer frame %d independently decodable = %v, want a keyframe every %d frames", i, got, tc.want)
				}
			}
		})
	}
}

func sensorLinkColorFrame(t *testing.T, left color.RGBA) ros2camera.Frame {
	t.Helper()
	frame := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := range 48 {
		for x := range 64 {
			value := left
			if x >= 32 {
				value = color.RGBA{B: 240, A: 255}
			}
			frame.SetRGBA(x, y, value)
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, frame, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return ros2camera.Frame{Data: encoded.Bytes(), Width: 64, Height: 48, Codec: ros2camera.CodecMJPEG}
}

func appendSensorLinkEncoded(t *testing.T, hub *deviceHub, stream []byte, frame *videoFrame, ok bool) []byte {
	t.Helper()
	if !ok {
		t.Fatalf("SensorLink subscribers did not receive decodable frames: %v", hub.terminalErr())
	}
	if frame.codec != agentpb.VideoCodec_VIDEO_CODEC_H264 || len(frame.data) == 0 {
		t.Fatalf("SensorLink subscriber received codec=%v bytes=%d", frame.codec, len(frame.data))
	}
	return append(stream, frame.data...)
}

func assertSensorLinkDecodedColor(t *testing.T, ctx context.Context, launch string, stream []byte, leftChannel int) {
	t.Helper()
	keyframes := annexBKeyframeStarts(stream)
	// Decode a complete interval at the end of the observation, excluding any
	// initial partial access unit and the final potentially partial pipe read.
	stream = stream[keyframes[len(keyframes)-2]:keyframes[len(keyframes)-1]]
	decode := exec.CommandContext(ctx, launch, "-q", "fdsrc", "fd=0", "!", "h264parse", "!", "avdec_h264", "!", "videoconvert", "!", "video/x-raw,format=RGB", "!", "fdsink", "fd=1")
	decode.Stdin = bytes.NewReader(stream)
	var stderr bytes.Buffer
	decode.Stderr = &stderr
	pixels, err := decode.Output()
	const frameBytes = 64 * 48 * 3
	if err != nil || len(pixels) < frameBytes || len(pixels)%frameBytes != 0 {
		t.Fatalf("SensorLink viewer decode failed: bytes=%d err=%v stderr=%s", len(pixels), err, stderr.String())
	}
	for offset := 0; offset < len(pixels); offset += frameBytes {
		for _, point := range []struct{ x, channel int }{{16, leftChannel}, {48, 2}} {
			index := offset + (24*64+point.x)*3
			for channel, value := range pixels[index : index+3] {
				if (channel == point.channel && value < 200) || (channel != point.channel && value > 45) {
					t.Fatalf("SensorLink decoded stale/incorrect image at x=%d: %v", point.x, pixels[index:index+3])
				}
			}
		}
	}
	t.Logf("decoded %d fresh 64x48 RGB frames, left channel %d", len(pixels)/frameBytes, leftChannel)
}
