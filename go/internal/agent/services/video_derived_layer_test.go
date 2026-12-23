package services

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func numberedJPEG(sampleID uint64) *videoFrame {
	return &videoFrame{data: []byte{0xFF, 0xD8, byte(sampleID), 0xFF, 0xD9}, codec: videoCodecMJPEG, native: true, auAligned: true,
		sampleID: sampleID, tsNs: 1_000 + sampleID, nativeNs: int64(2_000 + sampleID), sequence: uint32(sampleID), sequenceValid: true}
}

func (l *derivedLayer) pipelineArgs(shape pipelineShape) []string {
	args, _ := l.pipelineArgsFor(context.Background(), shape)
	return args
}

func TestDerivedLayerSensorLinkInputRate(t *testing.T) {
	layer, err := newDerivedLayer(derivedLayerConfig{
		format: videoCodecMJPEG, device: sensorLinkTestPath, framerate: 30,
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var samples int
	layer.observedFrameRate = func(context.Context) uint32 {
		samples++
		return 3
	}
	if _, fps := layer.pipelineArgsFor(t.Context(), pipelineShape{pixels: true}); fps != 30 || samples != 0 {
		t.Fatalf("pixel-only pipeline used %d fps and sampled %d times", fps, samples)
	}
	// Each launch gets one measurement. It must not change the nominal
	// rate a later launch sees, or the input caps of hardware encoders.
	for _, tc := range []struct {
		encoder string
		want    uint32
	}{{"x264enc", 3}, {"v4l2h264enc", 30}} {
		layer.encoder.element = tc.encoder
		samples = 0
		_, fps := layer.pipelineArgsFor(t.Context(), pipelineShape{encode: true, pixels: true})
		if fps != tc.want || samples != 1 || layer.framerate != 30 {
			t.Errorf("%s input=%d fps, nominal=%d fps, samples=%d, want %d, 30, 1", tc.encoder, fps, layer.framerate, samples, tc.want)
		}
	}
}

func TestDerivedFrameTags_ExactMatchReturnsTheSourceIdentityWithoutItsBytes(t *testing.T) {
	var tags derivedFrameTags
	first := tags.assign(numberedJPEG(7), 0)
	second := tags.assign(numberedJPEG(8), 33*time.Millisecond)
	if first != derivedTagBase || second != derivedTagBase+uint64(33*time.Millisecond) {
		t.Fatalf("tags = %d, %d, want the 1000-hour base plus the time since the child started", first, second)
	}
	for tag, want := range map[uint64]uint64{first: 7, second: 8} {
		source, known := tags.source(tag, 0)
		if !known || source.sampleID != want || source.tsNs != 1_000+want {
			t.Fatalf("source(%d) = %+v, %v, want sample %d", tag, source, known, want)
		}
		if source.data != nil {
			t.Error("the table keeps a source frame's bytes alive")
		}
	}
	if n := tags.unknownOutputs(); n != 0 {
		t.Errorf("unknown outputs = %d, want 0", n)
	}
}

func TestDerivedFrameTags_UndoesAConstantShift(t *testing.T) {
	var tags derivedFrameTags
	tag := tags.assign(numberedJPEG(3), time.Second)
	const shift = uint64(1000 * time.Hour)
	if source, known := tags.source(tag+shift, shift); !known || source.sampleID != 3 {
		t.Fatalf("source = %+v, %v, want sample 3", source, known)
	}
	if _, known := tags.source(tag+shift, 0); known {
		t.Fatal("a shifted timestamp matched without undoing the shift")
	}
	if _, known := tags.source(tag, shift); known {
		t.Fatal("a timestamp below the shift matched a frame")
	}
}

func TestDerivedFrameTags_UnknownTagIsCountedAndNeverGivenToANeighbour(t *testing.T) {
	var tags derivedFrameTags
	tag := tags.assign(numberedJPEG(1), 0)
	tags.assign(numberedJPEG(2), 2*time.Millisecond)
	if _, known := tags.source(tag+derivedTagSpacing, 0); known {
		t.Fatal("a timestamp between two tags was matched to one of them")
	}
	if n := tags.unknownOutputs(); n != 1 {
		t.Fatalf("unknown outputs = %d, want 1", n)
	}
}

// A decoder that keeps timestamps on its own clock hands each tag back
// rounded. Every output must still name its own frame, at any frame rate the
// tags can be a millisecond apart for.
func TestDerivedFrameTags_ATimestampRoundedByTheDecoderStillNamesItsFrame(t *testing.T) {
	roundings := map[string]func(ns uint64) uint64{
		"to microseconds, down": func(ns uint64) uint64 { return ns / 1000 * 1000 },
		"to microseconds, up":   func(ns uint64) uint64 { return (ns + 999) / 1000 * 1000 },
		// A 90 kHz clock: ticks of 11111.1 ns, converted back with integer division.
		"to 1/90000 s, down":    func(ns uint64) uint64 { return ns * 9 / 100000 * 100000 / 9 },
		"to 1/90000 s, nearest": func(ns uint64) uint64 { return (ns*9 + 50000) / 100000 * 100000 / 9 },
	}
	for name, rounded := range roundings {
		for _, shift := range []uint64{0, uint64(1000 * time.Hour)} {
			var tags derivedFrameTags
			sinceStart := time.Duration(0)
			for sampleID := uint64(1); sampleID <= 3*derivedTagTableFrames; sampleID++ {
				// Irregular arrivals, some inside the same millisecond.
				sinceStart += time.Duration(sampleID%5) * 400 * time.Microsecond
				tag := tags.assign(numberedJPEG(sampleID), sinceStart)
				if tag%derivedTagSpacing != 0 {
					t.Fatalf("%s: tag %d is not a multiple of the spacing", name, tag)
				}
				source, known := tags.source(rounded(tag)+shift, shift)
				if !known || source.sampleID != sampleID {
					t.Fatalf("%s, shift %d: the output of sample %d (tag %d, read back as %d) names %+v, %v",
						name, shift, sampleID, tag, rounded(tag), source, known)
				}
			}
			if n := tags.unknownOutputs(); n != 0 {
				t.Errorf("%s: %d outputs named no frame", name, n)
			}
		}
	}
}

func TestDerivedFrameTags_ATimestampHalfwayToTheNextTagNamesNoFrameItWasNotFedFor(t *testing.T) {
	var tags derivedFrameTags
	tag := tags.assign(numberedJPEG(1), 0)
	if source, known := tags.source(tag+derivedTagSpacing/2-1, 0); !known || source.sampleID != 1 {
		t.Fatalf("a timestamp just below halfway = %+v, %v, want sample 1", source, known)
	}
	if _, known := tags.source(tag+derivedTagSpacing/2, 0); known {
		t.Fatal("a timestamp halfway to a tag nothing was fed with named a frame")
	}
}

func TestDerivedFrameTags_ForgetsTheOldestBeyondItsBound(t *testing.T) {
	var tags derivedFrameTags
	var assigned []uint64
	for i := 0; i < derivedTagTableFrames+10; i++ {
		assigned = append(assigned, tags.assign(numberedJPEG(uint64(i+1)), time.Duration(i)*time.Millisecond))
	}
	if len(tags.sources) != derivedTagTableFrames || len(tags.oldest) != derivedTagTableFrames {
		t.Fatalf("table holds %d frames (%d in order), want %d", len(tags.sources), len(tags.oldest), derivedTagTableFrames)
	}
	if _, known := tags.source(assigned[9], 0); known {
		t.Error("a frame older than the bound is still in the table")
	}
	if source, known := tags.source(assigned[10], 0); !known || source.sampleID != 11 {
		t.Errorf("the oldest frame within the bound = %+v, %v, want sample 11", source, known)
	}
}

func TestDerivedFrameTags_ClearedTableKnowsNoEarlierTag(t *testing.T) {
	var tags derivedFrameTags
	before := tags.assign(numberedJPEG(1), time.Second)
	tags.clear()
	if _, known := tags.source(before, 0); known {
		t.Fatal("a tag from before the restart still names a frame")
	}
	if after := tags.assign(numberedJPEG(2), 0); after != derivedTagBase {
		t.Errorf("first tag after the restart = %d, want the base %d", after, derivedTagBase)
	}
}

func TestDerivedFrameTags_EveryTagIsAboveTheOneBefore(t *testing.T) {
	var tags derivedFrameTags
	var last uint64
	for i, sinceStart := range []time.Duration{time.Second, time.Second, time.Millisecond, -time.Hour, 2 * time.Second} {
		tag := tags.assign(numberedJPEG(uint64(i+1)), sinceStart)
		if tag <= last {
			t.Fatalf("tag %d = %d is not above the previous %d", i, tag, last)
		}
		last = tag
	}
	if last != derivedTagBase+uint64(2*time.Second) {
		t.Errorf("a tag whose time is ahead again = %d, want base plus 2s", last)
	}
}

type derivedPublications struct {
	mu     sync.Mutex
	frames []*videoFrame
}

func (p *derivedPublications) publish(source, derived *videoFrame) (bool, error) {
	if source.sampleID == 0 {
		return true, errSourceHasNoSampleID
	}
	derived.sampleID, derived.tsNs = source.sampleID, source.tsNs
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = append(p.frames, derived)
	return true, nil
}

func (p *derivedPublications) published() []*videoFrame {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*videoFrame(nil), p.frames...)
}

var derivedLayerElements = []string{"gdpdepay", "gdppay", "jpegdec"}

// fakeDerivedLayer builds a layer on whatever gst-launch-1.0 is first on PATH.
func fakeDerivedLayer(t *testing.T, demand encodeDemand, grace time.Duration) (*derivedLayer, *derivedPublications) {
	t.Helper()
	gstPath, available, err := gstDiscover()
	if err != nil {
		t.Fatal(err)
	}
	out := &derivedPublications{}
	layer, err := newDerivedLayer(derivedLayerConfig{
		logger: zap.NewNop(), device: "/dev/video4", format: videoCodecMJPEG,
		gstPath: gstPath, available: available, width: 640, height: 480, framerate: 30,
		grace: grace, demand: demand, publish: out.publish,
	})
	if err != nil {
		t.Fatal(err)
	}
	layer.restartPause = time.Millisecond
	return layer, out
}

func runDerivedLayer(t *testing.T, layer *derivedLayer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- layer.run(ctx) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-result:
			case <-time.After(5 * time.Second):
				t.Error("the derived layer did not stop when its ctx was cancelled")
			}
		})
		return err
	}
	t.Cleanup(func() { stop() }) //nolint:errcheck
	return stop
}

func waitForLaunches(t *testing.T, launchLog string, n int) []string {
	t.Helper()
	var launched []string
	// A launch creates the log before it writes its line, and an empty log
	// reads as one empty entry.
	waitUntil(t, "the child pipeline has started", func() bool {
		launched = launchedPipelines(t, launchLog)
		return len(launched) >= n && launched[len(launched)-1] != ""
	})
	if len(launched) != n {
		t.Fatalf("%d child pipelines started, want %d: %q", len(launched), n, launched)
	}
	return launched
}

const (
	derivedPicturesOutput = "queue max-size-buffers=2 max-size-bytes=0 max-size-time=0 leaky=downstream" +
		" ! videoconvert ! video/x-raw,format=YUY2 ! gdppay ! fdsink fd=3"
	derivedEncoder = "queue max-size-buffers=2 max-size-bytes=0 max-size-time=0 leaky=downstream" +
		" ! videoconvert ! video/x-raw,format=I420 ! x264enc tune=zerolatency speed-preset=ultrafast key-int-max=15 bframes=0 ! video/x-h264,profile=high" +
		" ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au ! gdppay ! fdsink"
	derivedPicturesOnly       = "-q fdsrc fd=0 ! gdpdepay ! jpegdec ! " + derivedPicturesOutput
	derivedPicturesAndEncoder = "-q fdsrc fd=0 ! gdpdepay ! jpegdec ! tee name=derived" +
		" derived. ! " + derivedPicturesOutput + " derived. ! " + derivedEncoder + " fd=4"
)

func TestDerivedLayer_RunsNoChildForNativeSubscribersAlone(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	demand := newFakeEncodeDemand(false, false)
	demand.native = true
	layer, _ := fakeDerivedLayer(t, demand, time.Second)
	stop := runDerivedLayer(t, layer)

	waitUntil(t, "the layer has read the demand", func() bool {
		_, encodes := demand.reported()
		return len(encodes) == 1
	})
	time.Sleep(100 * time.Millisecond)
	if launched := launchedPipelines(t, launchLog); len(launched) != 0 {
		t.Fatalf("a child ran with only native subscribers: %q", launched)
	}
	if _, encodes := demand.reported(); !reflect.DeepEqual(encodes, []bool{false}) {
		t.Errorf("setPipelineEncodes = %v, want [false]", encodes)
	}
	for i := uint64(1); i <= 10; i++ {
		layer.take(numberedJPEG(i))
	}
	if counts := layer.counts(); counts.notFed != 0 || len(layer.feed) != 0 {
		t.Errorf("frames were queued or counted as lost with no child to feed: %+v, %d queued", counts, len(layer.feed))
	}
	if err := stop(); err != context.Canceled {
		t.Errorf("run returned %v, want context.Canceled", err)
	}
}

func TestDerivedLayer_ShapesTheChildToItsSubscribers(t *testing.T) {
	for name, c := range map[string]struct {
		encoded, pixels bool
		want            string
	}{
		"pictures only":                          {false, true, derivedPicturesOnly},
		"a viewer alone still gets the pictures": {true, false, derivedPicturesAndEncoder},
		"a viewer and a pixel reader":            {true, true, derivedPicturesAndEncoder},
	} {
		t.Run(name, func(t *testing.T) {
			launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
			demand := newFakeEncodeDemand(c.encoded, c.pixels)
			layer, _ := fakeDerivedLayer(t, demand, time.Second)
			runDerivedLayer(t, layer)
			if launched := waitForLaunches(t, launchLog, 1); launched[0] != c.want {
				t.Errorf("child pipeline\n got %q\nwant %q", launched[0], c.want)
			}
			if _, encodes := demand.reported(); !reflect.DeepEqual(encodes, []bool{c.encoded}) {
				t.Errorf("setPipelineEncodes = %v, want [%v]", encodes, c.encoded)
			}
		})
	}
}

func TestDerivedLayer_CameraWhosePicturesAreTooLargeEncodesOnly(t *testing.T) {
	layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: videoCodecMJPEG, gstPath: "gst-launch-1.0",
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		width:     3840, height: 2160, framerate: 30})
	if err != nil {
		t.Fatal(err)
	}
	if shape := layer.needs(newFakeEncodeDemand(false, true)); shape != (pipelineShape{}) {
		t.Errorf("shape for a pixel reader of pictures over the picture limit = %+v, want no child", shape)
	}
	shape := layer.needs(newFakeEncodeDemand(true, true))
	if shape != (pipelineShape{encode: true}) {
		t.Fatalf("shape for a viewer = %+v, want the encoder alone", shape)
	}
	if got, want := strings.Join(layer.pipelineArgs(shape)[1:], " "), "-q fdsrc fd=0 ! gdpdepay ! jpegdec ! "+derivedEncoder+" fd=3"; got != want {
		t.Errorf("child pipeline\n got %q\nwant %q", got, want)
	}
}

func TestDerivedLayer_RestartsOnlyWhenTheEncoderIsAddedOrDropped(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	demand := newFakeEncodeDemand(false, true)
	const grace = 400 * time.Millisecond
	layer, _ := fakeDerivedLayer(t, demand, grace)
	runDerivedLayer(t, layer)
	waitForLaunches(t, launchLog, 1)

	demand.set(true, true)
	if launched := waitForLaunches(t, launchLog, 2); launched[1] != derivedPicturesAndEncoder {
		t.Fatalf("a viewer joining did not restart the child with the encoder: %q", launched[1])
	}

	// The stand-in child prints "encoded" on its stdout, as some encoders print
	// there; that must not end it either.
	for _, pixelReader := range []bool{false, true, false, true} {
		demand.set(true, pixelReader)
		time.Sleep(grace + grace/2)
		if launched := launchedPipelines(t, launchLog); len(launched) != 2 {
			t.Fatalf("pixel reader present=%v restarted the child under a viewer: %q", pixelReader, launched)
		}
	}

	viewerLeft := time.Now()
	demand.set(false, true)
	time.Sleep(grace / 2)
	if launched := launchedPipelines(t, launchLog); len(launched) != 2 {
		t.Fatalf("the encoder was dropped %v after the viewer left, inside the %v grace", time.Since(viewerLeft), grace)
	}
	if launched := waitForLaunches(t, launchLog, 3); launched[2] != derivedPicturesOnly {
		t.Fatalf("after the grace the child is not pictures only: %q", launched[2])
	}
	restarts, encodes := demand.reported()
	if restarts != 2 || !reflect.DeepEqual(encodes, []bool{false, true, false}) {
		t.Errorf("restarts=%d setPipelineEncodes=%v, want 2 and [false true false]", restarts, encodes)
	}
}

func derivedPicturesAndEncoderAt(preset string) string {
	return strings.Replace(derivedPicturesAndEncoder, "speed-preset=ultrafast", "speed-preset="+preset, 1)
}

func TestDerivedLayer_RunsItsEncoderAtTheFastestStatedPreset(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	demand := newFakeEncodeDemand(true, true)
	demand.stated = appconfig.EncodePresetMedium
	const grace = 400 * time.Millisecond
	layer, _ := fakeDerivedLayer(t, demand, grace)
	runDerivedLayer(t, layer)
	if launched := waitForLaunches(t, launchLog, 1); launched[0] != derivedPicturesAndEncoderAt("medium") {
		t.Fatalf("with medium stated the child is %q", launched[0])
	}

	demand.state(appconfig.EncodePresetVeryfast)
	if launched := waitForLaunches(t, launchLog, 2); launched[1] != derivedPicturesAndEncoderAt("veryfast") {
		t.Fatalf("a consumer stating veryfast did not restart the child at it: %q", launched[1])
	}

	left := time.Now()
	demand.state(appconfig.EncodePresetMedium)
	time.Sleep(grace / 2)
	if launched := launchedPipelines(t, launchLog); len(launched) != 2 {
		t.Fatalf("the encoder was slowed down %v after the consumer left, inside the %v grace", time.Since(left), grace)
	}
	if launched := waitForLaunches(t, launchLog, 3); launched[2] != derivedPicturesAndEncoderAt("medium") {
		t.Fatalf("after the grace the child is not back at medium: %q", launched[2])
	}
	want := []appconfig.EncodePreset{appconfig.EncodePresetMedium, appconfig.EncodePresetVeryfast, appconfig.EncodePresetMedium}
	if got := demand.reportedPresets(); !reflect.DeepEqual(got, want) {
		t.Errorf("the hub was told %q, want %q", got, want)
	}
}

func TestDerivedLayer_APicturesOnlyChildIsNotRestartedForAPreset(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	demand := newFakeEncodeDemand(false, true)
	const grace = 100 * time.Millisecond
	layer, _ := fakeDerivedLayer(t, demand, grace)
	runDerivedLayer(t, layer)
	waitForLaunches(t, launchLog, 1)
	for _, preset := range []appconfig.EncodePreset{appconfig.EncodePresetMedium, appconfig.EncodePresetUltrafast, noPreset} {
		demand.state(preset)
		time.Sleep(2 * grace)
		if launched := launchedPipelines(t, launchLog); len(launched) != 1 || launched[0] != derivedPicturesOnly {
			t.Fatalf("stating %q restarted a child that does not encode: %q", preset, launched)
		}
	}
}

func TestDerivedLayer_StopsItsChildWhenOnlyNativeSubscribersRemain(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	demand := newFakeEncodeDemand(true, false)
	demand.native = true
	layer, _ := fakeDerivedLayer(t, demand, 50*time.Millisecond)
	runDerivedLayer(t, layer)
	waitForLaunches(t, launchLog, 1)
	waitUntil(t, "the child takes frames", layer.feeding.Load)

	demand.set(false, false)
	waitUntil(t, "the child is stopped", func() bool { return !layer.feeding.Load() })
	waitUntil(t, "the layer reports it no longer encodes", func() bool {
		_, encodes := demand.reported()
		return reflect.DeepEqual(encodes, []bool{true, false})
	})
	time.Sleep(100 * time.Millisecond)
	if launched := launchedPipelines(t, launchLog); len(launched) != 1 {
		t.Fatalf("a child ran again with only native subscribers: %q", launched)
	}
}

func TestDerivedLayer_FeedingNeverBlocksCaptureAndCountsWhatItCouldNotFeed(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	layer, _ := fakeDerivedLayer(t, newFakeEncodeDemand(false, true), time.Second)
	runDerivedLayer(t, layer)
	waitUntil(t, "the child takes frames", layer.feeding.Load)

	// The stand-in child never reads its input, so the pipe fills and stays full.
	const offered = 2000
	frame := numberedJPEG(1)
	frame.data = make([]byte, 64*1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < offered; i++ {
			layer.take(frame)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("take blocked on a child that does not read")
	}
	counts := layer.counts()
	if counts.notFed == 0 || counts.notFed > offered {
		t.Fatalf("not fed = %d of %d offered to a child that reads nothing", counts.notFed, offered)
	}
	if queued := len(layer.feed); queued > derivedFeedQueueFrames {
		t.Errorf("%d frames queued, bound is %d", queued, derivedFeedQueueFrames)
	}
}

func TestDerivedLayer_TakesOnlyNumberedFramesOfItsOwnFormat(t *testing.T) {
	layer := &derivedLayer{format: videoCodecMJPEG, feed: make(chan *videoFrame, derivedFeedQueueFrames), created: time.Now()}
	layer.feeding.Store(true)
	unnumbered := numberedJPEG(0)
	h264 := numberedJPEG(5)
	h264.codec = agentpb.VideoCodec_VIDEO_CODEC_H264
	layer.take(unnumbered)
	layer.take(h264)
	if len(layer.feed) != 0 {
		t.Fatalf("%d frames queued, want none", len(layer.feed))
	}
	layer.take(numberedJPEG(6))
	if len(layer.feed) != 1 {
		t.Fatal("a numbered frame of the layer's format was not queued")
	}
}

func TestDerivedLayer_RestartsAChildThatExitsAndGivesUpWhenNoneProduces(t *testing.T) {
	launchLog := fakeGStreamerScript(t, "echo 'jpegdec: cannot decode' >&2\nexit 1\n", derivedLayerElements...)
	layer, _ := fakeDerivedLayer(t, newFakeEncodeDemand(true, true), time.Second)
	layer.tags.assign(numberedJPEG(1), 0)
	result := make(chan error, 1)
	go func() { result <- layer.run(context.Background()) }()
	var err error
	select {
	case err = <-result:
	case <-time.After(10 * time.Second):
		t.Fatal("the layer kept restarting a child that never produced a frame")
	}
	if !errors.As(err, new(derivedLayerGaveUp)) || !strings.Contains(err.Error(), "jpegdec: cannot decode") {
		t.Fatalf("run returned %v, want derivedLayerGaveUp carrying the child's own error output", err)
	}
	if launched := launchedPipelines(t, launchLog); len(launched) != derivedFailedStartsBeforeGivingUp {
		t.Errorf("%d children started, want %d", len(launched), derivedFailedStartsBeforeGivingUp)
	}
	if _, known := layer.tags.source(derivedTagBase, 0); known {
		t.Error("a tag from before the restarts still names a frame")
	}
}

// offerFrames stands in for a capture that keeps producing while the test runs.
func offerFrames(t *testing.T, layer *derivedLayer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for id := uint64(1); ctx.Err() == nil; id++ {
			layer.take(numberedJPEG(id))
			time.Sleep(5 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestDerivedLayer_GivesUpOnAChildThatTakesFramesAndPublishesNothing(t *testing.T) {
	launchLog := fakeGStreamerScript(t, "exec /bin/cat > /dev/null\n", derivedLayerElements...)
	layer, _ := fakeDerivedLayer(t, newFakeEncodeDemand(true, true), time.Second)
	// Long enough for the stand-in to start: a new script's first run is slow on macOS.
	layer.firstOutputTimeout = time.Second
	offerFrames(t, layer)
	result := make(chan error, 1)
	go func() { result <- layer.run(context.Background()) }()
	var err error
	select {
	case err = <-result:
	case <-time.After(10 * time.Second):
		t.Fatal("a child that publishes nothing ran on")
	}
	var gaveUp derivedLayerGaveUp
	if !errors.As(err, &gaveUp) || !strings.Contains(gaveUp.msg, "produced no usable one for 1s") {
		t.Fatalf("run returned %v, want derivedLayerGaveUp naming the silence", err)
	}
	if launched := launchedPipelines(t, launchLog); len(launched) != 1 {
		t.Errorf("%d children started, want the silent one alone", len(launched))
	}
	if counts := layer.counts(); counts.fed == 0 || counts.usable != 0 {
		t.Errorf("counts = %+v, want frames fed and no usable output", counts)
	}
}

func TestDerivedLayer_WatchLeavesAChildAloneWhileNoFrameIsOffered(t *testing.T) {
	layer := &derivedLayer{created: time.Now(), feed: make(chan *videoFrame, derivedFeedQueueFrames), format: videoCodecMJPEG,
		firstOutputTimeout: 50 * time.Millisecond, idleOutputTimeout: 50 * time.Millisecond}
	layer.feeding.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := layer.watchChild(ctx, layer.sinceCreated()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a child of a camera that delivers nothing was ended: %v", err)
	}
}

func TestDerivedLayer_WatchCountsUsableOutputNotBytes(t *testing.T) {
	out := &derivedPublications{}
	layer := &derivedLayer{publish: out.publish, demand: newFakeEncodeDemand(true, true), created: time.Now(),
		feed: make(chan *videoFrame, derivedFeedQueueFrames), format: videoCodecMJPEG,
		firstOutputTimeout: 150 * time.Millisecond, idleOutputTimeout: 150 * time.Millisecond}
	layer.feeding.Store(true)
	started := layer.sinceCreated()
	layer.lastUsableAt.Store(started)
	offerFrames(t, layer)

	// The child answers every 20 ms, but never with a tag the layer fed.
	r, w := derivedOutputPipe(t)
	stopWriting := make(chan struct{})
	defer close(stopWriting)
	go func() {
		gdp := &gdpWriter{w: w}
		for timestamp := uint64(1); ; timestamp++ {
			if gdp.buffer(timestamp, []byte("nobody's")) != nil {
				return
			}
			select {
			case <-stopWriting:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	go layer.publishOutput(layer.encodedOutput(r)) //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := layer.watchChild(ctx, started); !errors.Is(err, errDerivedChildSilent) {
		t.Fatalf("watch returned %v for a child whose every output is unusable, want errDerivedChildSilent", err)
	}
	if counts := layer.counts(); counts.unknownTags == 0 || counts.usable != 0 || counts.published != 0 {
		t.Errorf("counts = %+v, want unknown tags and nothing usable", counts)
	}
}

func derivedOutputPipe(t *testing.T) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.Close() //nolint:errcheck
		w.Close() //nolint:errcheck
	})
	return r, w
}

func TestDerivedLayer_PublishesEachOutputUnderTheFrameItsTagNames(t *testing.T) {
	out := &derivedPublications{}
	layer := &derivedLayer{publish: out.publish, demand: newFakeEncodeDemand(true, true), created: time.Now()}
	first := layer.tags.assign(numberedJPEG(41), 0)
	second := layer.tags.assign(numberedJPEG(42), time.Millisecond)

	r, w := derivedOutputPipe(t)
	gdp := &gdpWriter{w: w}
	if err := gdp.streamHeader("video/x-h264"); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []struct {
		timestamp uint64
		payload   string
	}{
		{second, "unit-42"},
		{second + derivedTagSpacing, "nobody's"},
		{first, "unit-41"},
		{first, ""},
	} {
		if err := gdp.buffer(unit.timestamp, []byte(unit.payload)); err != nil {
			t.Fatal(err)
		}
	}
	w.Close() //nolint:errcheck

	err := layer.publishOutput(layer.encodedOutput(r))
	if err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("publishOutput returned %v, want the end of the pipe", err)
	}
	var got []string
	for _, frame := range out.published() {
		if frame.codec != agentpb.VideoCodec_VIDEO_CODEC_H264 || !frame.auAligned {
			t.Errorf("published frame codec=%v auAligned=%v, want a whole H.264 access unit", frame.codec, frame.auAligned)
		}
		got = append(got, string(frame.data)+"@"+string(rune('0'+frame.sampleID-40)))
	}
	if want := []string{"unit-42@2", "unit-41@1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("published %v, want %v", got, want)
	}
	if counts := layer.counts(); counts.unknownTags != 1 || counts.unusable != 1 || counts.usable != 2 || counts.published != 2 {
		t.Errorf("counts = %+v, want 1 unknown tag, 1 unusable output, 2 usable and published", counts)
	}
}

func TestDerivedLayer_UndoesTheShiftTheChildReportsAndDropsMisSizedPictures(t *testing.T) {
	out := &derivedPublications{}
	layer := &derivedLayer{publish: out.publish, pictures: tinyTapFormat, demand: newFakeEncodeDemand(false, true), created: time.Now()}
	tag := layer.tags.assign(numberedJPEG(9), 0)

	r, w := derivedOutputPipe(t)
	if _, err := w.Write(gdpFixture(t, gdpShiftedSegmentPacket)); err != nil {
		t.Fatal(err)
	}
	gdp := &gdpWriter{w: w}
	const shift = uint64(1000 * time.Hour)
	for _, picture := range []string{"abcd", "abcdefgh"} {
		if err := gdp.buffer(tag+shift, []byte(picture)); err != nil {
			t.Fatal(err)
		}
	}
	w.Close() //nolint:errcheck

	layer.publishOutput(layer.picturesOutput(r)) //nolint:errcheck
	published := out.published()
	if len(published) != 1 || string(published[0].data) != "abcd" || published[0].sampleID != 9 {
		t.Fatalf("published %d pictures, want the one four-byte picture of sample 9", len(published))
	}
	if published[0].codec != agentpb.VideoCodec_VIDEO_CODEC_RAW || published[0].rawFmt != tinyTapFormat {
		t.Errorf("picture codec=%v format=%v, want RAW in the layer's picture format", published[0].codec, published[0].rawFmt)
	}
	if counts := layer.counts(); counts.unknownTags != 0 || counts.unusable != 1 {
		t.Errorf("counts = %+v, want no unknown tag and 1 unusable output", counts)
	}
}

func TestDerivedLayer_ReadsAndDiscardsPicturesNobodyWants(t *testing.T) {
	out := &derivedPublications{}
	demand := newFakeEncodeDemand(true, false)
	layer := &derivedLayer{publish: out.publish, pictures: tinyTapFormat, demand: demand, created: time.Now()}
	r, w := derivedOutputPipe(t)
	gdp := &gdpWriter{w: w}
	done := make(chan error, 1)
	go func() { done <- layer.publishOutput(layer.picturesOutput(r)) }()

	write := func(sampleID uint64) {
		t.Helper()
		if err := gdp.buffer(layer.tags.assign(numberedJPEG(sampleID), time.Duration(sampleID)*time.Millisecond), []byte("abcd")); err != nil {
			t.Fatal(err)
		}
	}
	write(1)
	write(2)
	waitUntil(t, "the unwanted pictures are read", func() bool { return layer.counts().usable == 2 })
	if n := len(out.published()); n != 0 {
		t.Fatalf("%d pictures were published with no pixel subscriber", n)
	}
	if layer.lastUsableAt.Load() == 0 {
		t.Error("a discarded picture does not count as the child producing")
	}
	demand.set(true, true)
	write(3)
	waitUntil(t, "a wanted picture is published", func() bool { return len(out.published()) == 1 })
	if got := out.published()[0]; got.sampleID != 3 || string(got.data) != "abcd" {
		t.Errorf("published sample %d %q, want sample 3", got.sampleID, got.data)
	}
	w.Close() //nolint:errcheck
	<-done
}

func TestNewDerivedLayer_IsUnavailableWithoutEveryElementItNeeds(t *testing.T) {
	complete := map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true}
	build := func(format agentpb.VideoCodec, available map[string]bool) (*derivedLayer, error) {
		return newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: format, gstPath: "gst-launch-1.0",
			available: available, width: 640, height: 480})
	}
	layer, err := build(videoCodecMJPEG, complete)
	if err != nil {
		t.Fatalf("a device with every element: %v", err)
	}
	if layer.encoder.element != "x264enc" || layer.framerate != 30 {
		t.Errorf("encoder=%q framerate=%d, want x264enc at the default 30", layer.encoder.element, layer.framerate)
	}
	if want := yuyvPictureFormat(640, 480); !reflect.DeepEqual(layer.pictures, want) {
		t.Errorf("pictures = %v, want the format today's tap produces, %v", layer.pictures, want)
	}

	for _, element := range []string{"gdpdepay", "gdppay", "jpegdec", "h264parse", "x264enc"} {
		without := map[string]bool{}
		for name := range complete {
			without[name] = name != element
		}
		if _, err := build(videoCodecMJPEG, without); err == nil {
			t.Errorf("a layer was built without %s", element)
		} else if element != "x264enc" && !strings.Contains(err.Error(), element) {
			t.Errorf("without %s the refusal is %q, which does not name it", element, err)
		}
	}
	vp8Only := map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "vp8enc": true, "webmmux": true}
	if _, err := build(videoCodecMJPEG, vp8Only); err == nil {
		t.Error("a layer was built on a device that can only encode VP8")
	}
	if _, err := build(videoCodecMJPEG, nil); err == nil {
		t.Error("a layer was built without an element listing")
	}
	if _, err := build(agentpb.VideoCodec_VIDEO_CODEC_VP8, complete); err == nil || !strings.Contains(err.Error(), "no derived frames are defined") {
		t.Errorf("a layer for a format with no transform: %v", err)
	}
}

func TestDerivedLayer_OffersPixelsAndRefusesRawAsAnMJPEGCaptureDoes(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	idRaw, chRaw, _ := h.subscribeKind(rawFrames)
	idPix, chPix, _ := h.subscribePixels()
	defer h.unsubscribe(idRaw)
	defer h.unsubscribe(idPix)

	layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: videoCodecMJPEG, gstPath: "gst-launch-1.0",
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		width:     640, height: 480, demand: h, publish: h.broadcastDerivedFrom})
	if err != nil {
		t.Fatal(err)
	}
	layer.offerTo(h)

	if _, open := <-chRaw; open {
		t.Fatal("a raw subscriber was left on a camera captured as JPEG")
	}
	refusal := h.subscriberErr(idRaw)
	if want := "camera is captured as MJPEG at 640x480; raw frames are not offered"; refusal == nil || !strings.Contains(refusal.Error(), want) {
		t.Fatalf("raw refusal = %v, want today's reason %q", refusal, want)
	}
	if err := h.subscriberErr(idPix); err != nil || len(chPix) != 0 {
		t.Fatalf("the pixel subscriber was turned away: %v", err)
	}
	if !layer.needs(h).pixels {
		t.Error("a pixel subscriber does not make the layer want pictures")
	}

	tooLarge, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: videoCodecMJPEG, gstPath: "gst-launch-1.0",
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		width:     3840, height: 2160, demand: h, publish: h.broadcastDerivedFrom})
	if err != nil {
		t.Fatal(err)
	}
	if tooLarge.pictures != nil || tooLarge.needs(h).pixels {
		t.Error("a layer whose pictures exceed the picture limit still plans a picture branch")
	}
}

// A camera at 1920x1080 has pictures for nodes, each larger than a default
// gRPC message, and a raw subscriber is still told what it was told before.
func TestDerivedLayer_A1920x1080CameraHasPicturesForNodesAndNoRawFrames(t *testing.T) {
	const pictureBytes = 1920 * 2 * 1080
	if pictureBytes <= maxRawFrameBytes {
		t.Fatalf("a 1920x1080 YUYV picture is %d bytes, within the %d a raw frame may have: this shows nothing", pictureBytes, maxRawFrameBytes)
	}
	for name, tc := range map[string]struct {
		format agentpb.VideoCodec
		rawWhy string
	}{
		"JPEG":  {videoCodecMJPEG, "camera is captured as MJPEG at 1920x1080; raw frames are not offered"},
		"H.264": {agentpb.VideoCodec_VIDEO_CODEC_H264, "camera streams H.264 natively; raw frames are not offered"},
	} {
		t.Run(name, func(t *testing.T) {
			h, cancel := newTestHub(t)
			defer cancel()
			idRaw, chRaw, _ := h.subscribeKind(rawFrames)
			idPix, chPix, _ := h.subscribePixels()
			defer h.unsubscribe(idRaw)
			defer h.unsubscribe(idPix)

			layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: tc.format, gstPath: "gst-launch-1.0",
				available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true, "avdec_h264": true},
				width:     1920, height: 1080, demand: h, publish: h.broadcastDerivedFrom})
			if err != nil {
				t.Fatal(err)
			}
			want := &agentpb.RawFormat{Width: 1920, Height: 1080, Fourcc: fourccYUYV, BytesPerLine: 3840}
			if !proto.Equal(layer.pictures, want) || !layer.needs(h).pixels {
				t.Fatalf("pictures = %v (a picture branch: %v), want %v for the pixel subscriber", layer.pictures, layer.needs(h).pixels, want)
			}
			layer.offerTo(h)

			if _, open := <-chRaw; open {
				t.Fatal("a raw subscriber was left on the camera")
			}
			if refusal := h.subscriberErr(idRaw); refusal == nil || !strings.Contains(refusal.Error(), tc.rawWhy) {
				t.Fatalf("raw refusal = %v, want today's reason %q", refusal, tc.rawWhy)
			}
			if _, _, err := h.subscribeKind(rawFrames); err == nil || !strings.Contains(err.Error(), tc.rawWhy) {
				t.Fatalf("a raw subscriber that joins later: %v, want today's reason %q", err, tc.rawWhy)
			}

			output := layer.picturesOutput(nil)
			if !output.usable(pictureBytes) || output.maxPayload < pictureBytes {
				t.Fatalf("the layer reads pictures of up to %d bytes and calls one of %d usable: %v", output.maxPayload, pictureBytes, output.usable(pictureBytes))
			}
			if _, err := h.broadcastDerivedFrom(&videoFrame{sampleID: 7}, output.frame(make([]byte, pictureBytes))); err != nil {
				t.Fatal(err)
			}
			select {
			case picture := <-chPix:
				if len(picture.data) != pictureBytes || picture.sampleID != 7 || !proto.Equal(picture.rawFmt, want) {
					t.Fatalf("the pixel subscriber got %d bytes of %v for sample %d, want the whole picture of sample 7", len(picture.data), picture.rawFmt, picture.sampleID)
				}
			default:
				t.Fatalf("the pixel subscriber got no picture: the hub does not hand on one of %d bytes", pictureBytes)
			}
		})
	}
}

// What a gRPC raw subscriber is sent stays within a default gRPC message
// whatever a producer publishes: a frame above that goes to pixel subscribers
// alone, and one above the picture limit to nobody.
func TestDeviceHub_ARawSubscriberIsNeverSentAFrameAboveADefaultGRPCMessage(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	idRaw, chRaw, _ := h.subscribeKind(rawFrames)
	idPix, chPix, _ := h.subscribePixels()
	defer h.unsubscribe(idRaw)
	defer h.unsubscribe(idPix)
	uncompressed := func(bytes int) *videoFrame {
		return &videoFrame{data: make([]byte, bytes), codec: agentpb.VideoCodec_VIDEO_CODEC_RAW}
	}

	h.broadcast(uncompressed(maxRawFrameBytes))
	if len(chRaw) != 1 || len(chPix) != 1 {
		t.Fatalf("a frame of %d bytes reached %d raw and %d pixel subscriber(s), want both", maxRawFrameBytes, len(chRaw), len(chPix))
	}
	h.broadcast(uncompressed(maxRawFrameBytes + 1))
	if len(chRaw) != 1 || len(chPix) != 2 {
		t.Fatalf("a frame of %d bytes: the raw subscriber holds %d frame(s) and the pixel subscriber %d, want it sent to the pixel subscriber alone",
			maxRawFrameBytes+1, len(chRaw), len(chPix))
	}
	const pictureLimit = 1920 * 2 * 1080
	h.broadcast(uncompressed(pictureLimit))
	h.broadcast(uncompressed(pictureLimit + 1))
	if len(chRaw) != 1 || len(chPix) != 3 {
		t.Fatalf("frames of %d and %d bytes: the raw subscriber holds %d frame(s) and the pixel subscriber %d, want the first sent to the pixel subscriber alone and the second to nobody",
			pictureLimit, pictureLimit+1, len(chRaw), len(chPix))
	}
}

// The picture bound is a count of bytes, the bytes of one 1920x1080 YUYV
// picture, and holds from above wherever a picture is declared or read.
func TestPictureBound_IsTheBytesOfOne1920x1080YUYVPictureAndNoMore(t *testing.T) {
	const pictureLimit = 1920 * 2 * 1080
	for _, size := range [][2]uint32{{1920, 1080}, {2560, 810}, {3840, 540}} {
		if f := yuyvPictureFormat(size[0], size[1]); f == nil || f.GetBytesPerLine()*f.GetHeight() != pictureLimit {
			t.Errorf("a %dx%d picture, of exactly %d bytes, is declared as %v", size[0], size[1], pictureLimit, f)
		}
	}
	for _, size := range [][2]uint32{{1928, 1080}, {1920, 1082}, {2560, 812}} {
		if f := yuyvPictureFormat(size[0], size[1]); f != nil {
			t.Errorf("a %dx%d picture, of %d bytes, is declared as %v; want none above %d bytes", size[0], size[1], size[0]*2*size[1], f, pictureLimit)
		}
	}
	available := map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true, "avdec_h264": true}
	for name, format := range map[string]agentpb.VideoCodec{"JPEG": videoCodecMJPEG, "H.264": agentpb.VideoCodec_VIDEO_CODEC_H264} {
		over, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: format, gstPath: "gst-launch-1.0", available: available,
			width: 1928, height: 1080, demand: newFakeEncodeDemand(false, true)})
		if err != nil {
			t.Fatal(err)
		}
		if over.pictures != nil || over.needs(newFakeEncodeDemand(false, true)).pixels {
			t.Errorf("%s: a layer at 1928x1080, whose picture is 4164480 bytes, has pictures %v", name, over.pictures)
		}
		at, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: format, gstPath: "gst-launch-1.0", available: available,
			width: 1920, height: 1080, demand: newFakeEncodeDemand(false, true)})
		if err != nil {
			t.Fatal(err)
		}
		// The reader of the child's pictures refuses a payload above the bound
		// from its header, before any of it is read into memory.
		var stream bytes.Buffer
		w := &gdpWriter{w: &stream}
		for _, payloadBytes := range []int{pictureLimit, pictureLimit + 1} {
			if err := w.buffer(1, make([]byte, payloadBytes)); err != nil {
				t.Fatal(err)
			}
		}
		reader := &gdpReader{r: &stream, maxPayload: at.picturesOutput(nil).maxPayload}
		if _, length, err := reader.nextBufferHeader(); err != nil || length != pictureLimit {
			t.Errorf("%s: a picture of %d bytes from the child: %d bytes, %v", name, pictureLimit, length, err)
		}
		if _, _, err := reader.nextBufferHeader(); !errors.Is(err, errGDPPayloadTooLarge) {
			t.Errorf("%s: a payload of %d bytes from the child: %v, want errGDPPayloadTooLarge", name, pictureLimit+1, err)
		}
	}
}

// A picture of exactly a raw frame's limit is one a tap could carry, and is
// kept under a viewer like any smaller one.
func TestDerivedLayer_APictureOfExactlyARawFramesLimitIsKeptUnderAViewer(t *testing.T) {
	layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), format: videoCodecMJPEG, gstPath: "gst-launch-1.0",
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		width:     2016, height: 1024, framerate: 30})
	if err != nil {
		t.Fatal(err)
	}
	if bytes := rawFormatBytes(layer.pictures); bytes != 4*1024*1024-64*1024 {
		t.Fatalf("a 2016x1024 picture is %d bytes, want exactly the raw frame limit", bytes)
	}
	if shape := layer.needs(newFakeEncodeDemand(true, false)); !shape.encode || !shape.pixels {
		t.Errorf("shape for a viewer alone = %+v, want the picture branch kept", shape)
	}
}

const derived1080pEncoderOnly = "-q fdsrc fd=0 ! gdpdepay ! jpegdec ! " + derivedEncoder + " fd=3"

// A picture above a default gRPC message is converted only while a pixel
// subscriber reads it. A smaller one is kept under a viewer, so that a pixel
// subscriber never restarts the viewer's stream; at 1920x1080 that would cost
// every viewer and recording the conversion and the read of every picture.
func TestDerivedLayer_A1920x1080PictureIsConvertedOnlyWhileAPixelSubscriberReads(t *testing.T) {
	launchLog := fakeGStreamer(t, 0, derivedLayerElements...)
	gstPath, available, err := gstDiscover()
	if err != nil {
		t.Fatal(err)
	}
	h, cancel := newTestHub(t)
	defer cancel()
	idViewer, viewer, err := h.subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(idViewer)
	go func() {
		for range viewer {
		}
	}()
	const grace = 400 * time.Millisecond
	layer, err := newDerivedLayer(derivedLayerConfig{logger: zap.NewNop(), device: "/dev/video4", format: videoCodecMJPEG,
		gstPath: gstPath, available: available, width: 1920, height: 1080, framerate: 30,
		grace: grace, demand: h, publish: h.broadcastDerivedFrom})
	if err != nil {
		t.Fatal(err)
	}
	if layer.pictures == nil {
		t.Fatal("a 1920x1080 JPEG camera's layer has no pictures")
	}
	layer.restartPause = time.Millisecond
	runDerivedLayer(t, layer)

	if launched := waitForLaunches(t, launchLog, 1); launched[0] != derived1080pEncoderOnly {
		t.Fatalf("with a viewer alone the child is\n     %q\nwant %q, with no picture branch", launched[0], derived1080pEncoderOnly)
	}
	time.Sleep(grace + grace/2)
	if launched := launchedPipelines(t, launchLog); len(launched) != 1 {
		t.Fatalf("with a viewer alone the child was replaced: %q", launched)
	}

	idPictures, pictures, err := h.subscribePixels()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range pictures {
		}
	}()
	if launched := waitForLaunches(t, launchLog, 2); launched[1] != derivedPicturesAndEncoder {
		t.Fatalf("with a pixel subscriber the child is\n     %q\nwant %q", launched[1], derivedPicturesAndEncoder)
	}

	h.unsubscribe(idPictures)
	if launched := waitForLaunches(t, launchLog, 3); launched[2] != derived1080pEncoderOnly {
		t.Fatalf("once the pixel subscriber left the child is\n     %q\nwant %q, with no picture branch", launched[2], derived1080pEncoderOnly)
	}
}

func TestDeviceHub_HandsEachNumberedFrameToItsDerivedLayer(t *testing.T) {
	h, cancel := newTestHub(t)
	defer cancel()
	h.sampleSeq = new(atomic.Uint64)
	id, _, _ := h.subscribeKind(nativeFrames)
	defer h.unsubscribe(id)

	layer := &derivedLayer{format: videoCodecMJPEG, feed: make(chan *videoFrame, derivedFeedQueueFrames)}
	layer.feeding.Store(true)
	detach := h.feedDerivedLayer(layer)
	h.produceCaptured([]byte{0xFF, 0xD8, 0xFF, 0xD9}, frameTimestamp{wallNs: 5, native: true}, videoCodecMJPEG)
	if len(layer.feed) != 1 {
		t.Fatal("the hub did not hand its layer the frame it produced")
	}
	if frame := <-layer.feed; frame.sampleID != 1 || frame.tsNs != 5 {
		t.Fatalf("the layer got sample %d at %d, want the numbered frame", frame.sampleID, frame.tsNs)
	}
	h.broadcast(&videoFrame{data: []byte{1}, codec: videoCodecMJPEG, sampleID: 1})
	if len(layer.feed) != 0 {
		t.Fatal("a frame that was only broadcast reached the layer")
	}
	detach()
	h.produceCaptured([]byte{0xFF, 0xD8, 0xFF, 0xD9}, frameTimestamp{wallNs: 6, native: true}, videoCodecMJPEG)
	if len(layer.feed) != 0 {
		t.Fatal("the hub fed a layer after it was detached")
	}
}

func TestKeyframeArg_VideoToolboxDoesNotReorderFrames(t *testing.T) {
	for _, encoder := range []string{"vtenc_h264", "vtenc_h264_hw"} {
		if got, want := keyframeArg(encoder, 15), " max-keyframe-interval=15 realtime=true allow-frame-reordering=false"; got != want {
			t.Errorf("keyframeArg(%q) = %q, want %q", encoder, got, want)
		}
	}
}

func TestRunPipelinesShapedBy_PixelReadersNeverRestartAPipelineThatEncodes(t *testing.T) {
	demand := newFakeEncodeDemand(false, false)
	demand.native = true
	launches := newRecordedLaunches()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	const grace = 100 * time.Millisecond
	go func() { result <- runPipelinesShapedBy(ctx, demand, grace, branchesOnDemand, "", launches.launch) }()

	if shape := launches.next(t, time.Second); shape != (pipelineShape{}) {
		t.Fatalf("first launch %+v, want no branch for native subscribers alone", shape)
	}
	demand.set(false, true)
	if shape := launches.next(t, time.Second); shape != (pipelineShape{pixels: true}) {
		t.Fatalf("launch after a pixel subscriber joined = %+v, want pictures only", shape)
	}
	demand.set(true, true)
	if shape := launches.next(t, time.Second); shape != (pipelineShape{encode: true, pixels: true}) {
		t.Fatalf("launch after a viewer joined = %+v, want pictures and the encoder", shape)
	}
	demand.set(true, false)
	launches.none(t, 3*grace)
	demand.set(true, true)
	launches.none(t, 3*grace)
	demand.set(false, true)
	launches.none(t, grace/2)
	if shape := launches.next(t, time.Second); shape != (pipelineShape{pixels: true}) {
		t.Fatalf("launch after the grace without a viewer = %+v, want pictures only", shape)
	}
	demand.set(false, false)
	if shape := launches.next(t, time.Second); shape != (pipelineShape{}) {
		t.Fatalf("launch after the grace with native subscribers alone = %+v, want no branch", shape)
	}
	cancel()
	if err := <-result; err != context.Canceled {
		t.Fatalf("returned %v, want context.Canceled", err)
	}
}

func TestRunPipelinesShapedBy_RestartsALaunchThatEndedRestartable(t *testing.T) {
	demand := newFakeEncodeDemand(true, false)
	launches := newRecordedLaunches()
	var failures atomic.Int32
	launches.failWith = func(pipelineShape) error {
		if failures.Add(1) <= 2 {
			return errPipelineEndedRestartable
		}
		return nil
	}
	stop := runShaped(t, demand, time.Second, launches)
	for i := 0; i < 3; i++ {
		if shape := launches.next(t, time.Second); !shape.encode {
			t.Fatalf("launch %d has no encoder", i)
		}
	}
	launches.none(t, 50*time.Millisecond)
	if restarts, _ := demand.reported(); restarts != 2 {
		t.Errorf("encodedStreamRestarted called %d times, want once per restart, 2", restarts)
	}
	if err := stop(); err != context.Canceled {
		t.Errorf("returned %v, want context.Canceled", err)
	}
}
