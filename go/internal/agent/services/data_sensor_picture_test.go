package services

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/foxglove/mcap/go/mcap"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func picturedBridge(t *testing.T, svc *VideoService) (adapter *sensorROS2DataAdapter, bridge *ros2sensor.Bridge, thermal, temperature *ros2sensor.Channel) {
	t.Helper()
	bridge, thermal, temperature = porchBridge(t)
	adapter = newSensorROS2DataAdapter(bridge).(*sensorROS2DataAdapter)
	adapter.pictures.video = func() *VideoService { return svc }
	adapter.pictures.monotonicMapping = steadyMonotonicMapping()
	return adapter, bridge, thermal, temperature
}

// steadyMonotonicMapping maps CLOCK_MONOTONIC onto the receipt clock by an
// offset read once, as on a device that does not suspend while it records.
func steadyMonotonicMapping() func() (data.MonotonicMappingSample, error) {
	_, receipt, _, _ := data.CaptureReceipt()
	offset := receipt - monotonicNs()
	return func() (data.MonotonicMappingSample, error) {
		_, now, _, _ := data.CaptureReceipt()
		return data.MonotonicMappingSample{BootBeforeNanos: now, MonotonicNanos: now - offset, BootAfterNanos: now, OffsetLowerNanos: offset, OffsetUpperNanos: offset}, nil
	}
}

// picturesAreTimedByWhenTheirReadingsWereTaken checks the rule a camera
// recording holds: a frame's canonical time is its capture time moved onto
// the canonical clock, so the two differ by one constant.
func picturesAreTimedByWhenTheirReadingsWereTaken(t *testing.T, index []cameraIndexRecord) {
	t.Helper()
	for i, record := range index {
		if record.NativeClockDomain != producedFrameClock || !strings.HasPrefix(record.MappingSegment, "monotonic-boottime-") {
			t.Fatalf("picture %d is timed on %s by %s, want its reading's time mapped from %s", i, record.NativeClockDomain, record.MappingSegment, producedFrameClock)
		}
		if offset, first := record.CanonicalEpisodeNanos-record.NativeTimestampNanos, index[0].CanonicalEpisodeNanos-index[0].NativeTimestampNanos; offset != first {
			t.Fatalf("picture %d has canonical time %d ns from its capture time, picture 0 has %d: not one rule", i, offset, first)
		}
	}
}

func storing(t *testing.T, adapter *sensorROS2DataAdapter, id, store string) data.Source {
	t.Helper()
	source, ok := sourceByID(adapter.Discover(context.Background()), id)
	if !ok {
		t.Fatalf("%s is not a source", id)
	}
	if store != "" {
		source.Capture = &data.SourceCapture{Store: store}
	}
	return source
}

// Without a capture block, or with store: data, the recording is the bag's
// own capture and nothing is drawn, produced or joined.
func TestSensorSourceWithoutPictureRecordsOnlyItsData(t *testing.T) {
	svc := NewVideoService(context.Background(), zap.NewNop(), nil)
	defer svc.Shutdown()
	adapter, bridge, thermalChannel, _ := picturedBridge(t, svc)
	for _, store := range []string{"", data.CaptureStoreData} {
		episode := t.TempDir()
		capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "e", Directory: episode}, []data.Source{storing(t, adapter, testThermalSourceID, store)})
		if err != nil {
			t.Fatal(err)
		}
		if _, plain := capture.(*sensorROS2Capture); !plain {
			t.Fatalf("store %q is recorded by %T, want the bag recorder alone", store, capture)
		}
		thermalChannel.WriteFrame(&sensorlink.SensorFrame{Payload: make([]byte, 1536)})
		if !nothingIsProduced(svc) {
			t.Fatalf("store %q produced a picture source", store)
		}
		results, err := capture.Stop(context.Background())
		if err != nil || len(results) != 1 || results[0].Count != 1 || results[0].SourceDetail != "" {
			t.Fatalf("store %q results = %+v, %v", store, results, err)
		}
		if _, err := os.Stat(filepath.Join(episode, "cameras")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("store %q wrote a camera recording: %v", store, err)
		}
	}
	_ = bridge
}

// A source whose readings are not a grid cannot be drawn: asked for a picture
// only, it keeps its data and says why; the deploy says so beforehand.
func TestSensorSourceThatCannotBeRenderedKeepsItsDataAndSaysWhy(t *testing.T) {
	svc := NewVideoService(context.Background(), zap.NewNop(), nil)
	defer svc.Shutdown()
	adapter, _, _, temperatureChannel := picturedBridge(t, svc)
	const temperatureID = "ros2:sensorlink:domain-0:/sensorlink/porch/temperature"
	const why = "picture not recorded: its readings (sensor_msgs/msg/Temperature) are not a grid of values, which is what can be rendered"
	for _, store := range []string{data.CaptureStorePicture, data.CaptureStoreBoth} {
		episode := t.TempDir()
		capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "e", Directory: episode}, []data.Source{storing(t, adapter, temperatureID, store)})
		if err != nil || capture == nil {
			t.Fatalf("Start = %v, %v", capture, err)
		}
		temperatureChannel.WriteFrame(&sensorlink.SensorFrame{Payload: []byte{0, 0, 0xa0, 0x41}})
		results, err := capture.Stop(context.Background())
		if err != nil || len(results) != 1 || results[0].SourceID != temperatureID || results[0].Count != 1 || results[0].SourceDetail != why {
			t.Fatalf("store %s results = %+v, %v", store, results, err)
		}
		if !nothingIsProduced(svc) {
			t.Fatalf("store %s left a picture source", store)
		}
	}

	warnings := adapter.DeployWarnings(context.Background(), data.Campaign{Sources: []data.CampaignSource{
		{ROS2: "sensorlink:domain-0:/sensorlink/porch/temperature", Capture: &data.SourceCapture{Store: data.CaptureStorePicture}},
		{ROS2: "rmw_cyclonedds_cpp:domain-42:/lidar/points", Capture: &data.SourceCapture{Store: data.CaptureStoreBoth}},
		{ROS2: "sensorlink:domain-0:" + testThermalTopic, Capture: &data.SourceCapture{Store: data.CaptureStoreBoth}},
		{ROS2: "sensorlink:domain-0:/sensorlink/porch/temperature"},
	}})
	if len(warnings) != 2 || !strings.Contains(warnings[0], "/sensorlink/porch/temperature asks for store: picture, but no picture can be made of it: its readings (sensor_msgs/msg/Temperature) are not a grid") ||
		!strings.Contains(warnings[1], "/lidar/points asks for store: both, but a picture is made only of a sensor topic this agent publishes itself") {
		t.Fatalf("deploy warnings = %q", warnings)
	}
}

func readPictureIndex(t *testing.T, episode string) []cameraIndexRecord {
	t.Helper()
	f, err := os.Open(filepath.Join(episode, "cameras", safeCaptureName(testThermalSourceID), "index.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var records []cameraIndexRecord
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var record cameraIndexRecord
		if json.Unmarshal(lines.Bytes(), &record) != nil {
			break // a line still being written
		}
		records = append(records, record)
	}
	return records
}

// store: both keeps the bag and, beside it, a camera recording of the
// pictures: one frame per reading from the first one encoded, each with its
// reading's number and time. Nothing of it outlives the episode.
func TestSensorSourceStoringBothRecordsTheBagAndAPictureOfEveryReading(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("GStreamer is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	if _, err := svc.derivedLayerFor(nil, videoCodecMJPEG, "", sensorPictureWidth, sensorPictureWidth, 0); err != nil {
		t.Skipf("this GStreamer cannot derive H.264 from JPEG: %v", err)
	}
	adapter, _, thermalChannel, _ := picturedBridge(t, svc)
	episode := t.TempDir()
	if !nothingIsProduced(svc) {
		t.Fatal("a picture source exists before any campaign asks")
	}
	capture, err := adapter.Start(ctx, data.CaptureSession{ID: "episode-test", Directory: episode}, []data.Source{storing(t, adapter, testThermalSourceID, data.CaptureStoreBoth)})
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	grid := gridValues(&ros2sensor.Grid{Width: 32, Height: 24, PerDegreeCelsius: 50}, 5, 5, 20, 10)
	const wanted = 8
	written := 0
	write := func() {
		if !thermalChannel.WriteFrame(&sensorlink.SensorFrame{Seq: uint32(written), Payload: grid}) {
			t.Fatal("a thermal frame was not turned into a message")
		}
		written++
		time.Sleep(100 * time.Millisecond)
	}
	// The encoder takes a moment to start; readings before its first frame
	// are in the bag and not in the video.
	for len(readPictureIndex(t, episode)) < wanted {
		if ctx.Err() != nil {
			t.Fatalf("only %d pictures were recorded of %d readings", len(readPictureIndex(t, episode)), written)
		}
		write()
	}
	first := readPictureIndex(t, episode)[0]
	waitUntil(t, "every reading from the first one recorded to have its picture", func() bool {
		return len(readPictureIndex(t, episode)) == written-int(*first.Sequence)+1
	})
	results, err := capture.Stop(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := readPictureIndex(t, episode)

	// The bag: every reading, at the time the bridge placed it.
	key := safeCaptureName("ros2:sensorlink:domain-0")
	f, err := os.Open(filepath.Join(episode, "ros2", key, key+"_0.mcap"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := mcap.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	it, err := reader.Messages()
	if err != nil {
		t.Fatal(err)
	}
	var readingTimes []int64
	for {
		_, channel, message, err := it.NextInto(nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if channel.Topic == testThermalTopic {
			readingTimes = append(readingTimes, int64(message.PublishTime))
		}
	}
	if len(readingTimes) != written {
		t.Fatalf("the bag holds %d readings of %d written", len(readingTimes), written)
	}

	// The camera recording: frame n is reading n, at reading n's time.
	if len(index) != written-int(*first.Sequence)+1 {
		t.Fatalf("%d pictures recorded from reading %d of %d", len(index), *first.Sequence, written)
	}
	for i, record := range index {
		if record.Sequence == nil || *record.Sequence != *first.Sequence+uint32(i) {
			t.Fatalf("picture %d has number %v, want %d: one per reading, none passed over", i, record.Sequence, *first.Sequence+uint32(i))
		}
		if want := readingTimes[*record.Sequence-1]; record.AgentCaptureRealtimeNanos != uint64(want) {
			t.Fatalf("picture of reading %d is timed %d, want the reading's %d", *record.Sequence, record.AgentCaptureRealtimeNanos, want)
		}
		if record.Codec != codecIndexName(agentpb.VideoCodec_VIDEO_CODEC_H264) || record.ByteSize == 0 || record.SampleID == 0 {
			t.Fatalf("picture %d is indexed as %+v, want encoded video", i, record)
		}
		if want := "cameras/" + safeCaptureName(testThermalSourceID) + "/"; !strings.HasPrefix(record.Segment, want) {
			t.Fatalf("picture %d is stored in %q, want under %s", i, record.Segment, want)
		}
		if info, err := os.Stat(filepath.Join(episode, record.Segment)); err != nil || info.Size() < record.ByteOffset+int64(record.ByteSize) {
			t.Fatalf("picture %d names bytes its segment %q does not hold: %v", i, record.Segment, err)
		}
	}

	picturesAreTimedByWhenTheirReadingsWereTaken(t, index)

	// One result for the source: the bag's count, with the picture said.
	if len(results) != 1 || results[0].SourceID != testThermalSourceID || results[0].Count != uint64(written) {
		t.Fatalf("results = %+v", results)
	}
	if want := fmt.Sprintf("picture: %d frames recorded as video", len(index)); !strings.Contains(results[0].SourceDetail, want) {
		t.Fatalf("source detail %q does not say %q", results[0].SourceDetail, want)
	}
	waitUntil(t, "the picture source to be gone once no campaign asks", func() bool { return nothingIsProduced(svc) })
	thermalChannel.WriteFrame(&sensorlink.SensorFrame{Seq: 99, Payload: grid})
	if !nothingIsProduced(svc) {
		t.Fatal("a reading after the episode produced a picture source")
	}
}

// store: picture keeps the picture instead of the bag.
func TestSensorSourceStoringPictureRecordsNoBag(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("GStreamer is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	if _, err := svc.derivedLayerFor(nil, videoCodecMJPEG, "", sensorPictureWidth, sensorPictureWidth, 0); err != nil {
		t.Skipf("this GStreamer cannot derive H.264 from JPEG: %v", err)
	}
	adapter, _, thermalChannel, _ := picturedBridge(t, svc)
	episode := t.TempDir()
	capture, err := adapter.Start(ctx, data.CaptureSession{ID: "episode-test", Directory: episode}, []data.Source{storing(t, adapter, testThermalSourceID, data.CaptureStorePicture)})
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	for len(readPictureIndex(t, episode)) < 3 {
		if ctx.Err() != nil {
			t.Fatal("no pictures were recorded")
		}
		thermalChannel.WriteFrame(&sensorlink.SensorFrame{Payload: make([]byte, 1536)})
		time.Sleep(100 * time.Millisecond)
	}
	results, err := capture.Stop(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if frames := uint64(len(readPictureIndex(t, episode))); len(results) != 1 || results[0].SourceID != testThermalSourceID || results[0].Count != frames || results[0].ClockDomain != producedFrameClock {
		t.Fatalf("results = %+v, want the %d pictures as the source's own result", results, frames)
	}
	if _, err := os.Stat(filepath.Join(episode, "ros2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store: picture wrote a bag: %v", err)
	}
	waitUntil(t, "the picture source to be gone", func() bool { return nothingIsProduced(svc) })
}

// tappedTopic stands in for the bridge with one open grid topic, so a test
// places its readings where it wants them.
type tappedTopic struct {
	topic ros2sensor.Topic
	taps  []func(ros2sensor.Message)
}

func (b *tappedTopic) Topics() []ros2sensor.Topic { return []ros2sensor.Topic{b.topic} }

func (b *tappedTopic) Tap(fn func(ros2sensor.Message)) (remove func()) {
	b.taps = append(b.taps, fn)
	return func() {}
}

func (b *tappedTopic) reading(taken time.Time, values []byte) {
	for _, tap := range b.taps {
		tap(ros2sensor.Message{Topic: b.topic.Name, Type: b.topic.Type, Grid: b.topic.Grid, Values: values, Taken: taken, Arrival: time.Now()})
	}
}

// A picture is timed by when its reading was taken, not by when it reached
// the recorder: readings a stalled link delivers at once, placed half a second
// apart, are half a second apart in the recording.
func TestSensorPicturesOfReadingsArrivingInABurstAreTimedByWhenTheyWereTaken(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("GStreamer is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	if _, err := svc.derivedLayerFor(nil, videoCodecMJPEG, "", sensorPictureWidth, sensorPictureWidth, 0); err != nil {
		t.Skipf("this GStreamer cannot derive H.264 from JPEG: %v", err)
	}
	grid := &ros2sensor.Grid{Width: 32, Height: 24, PerDegreeCelsius: 50}
	bridge := &tappedTopic{topic: ros2sensor.Topic{Name: testThermalTopic, Type: "sensor_msgs/msg/Image", Grid: grid}}
	pictures := &sensorPictures{bridge: bridge, video: func() *VideoService { return svc }, monotonicMapping: steadyMonotonicMapping()}
	episode := t.TempDir()
	values := gridValues(grid, 5, 5, 20, 10)
	recording := pictures.record(data.CaptureSession{ID: "episode-test", Directory: episode}, data.Source{ID: testThermalSourceID, Kind: "ros2"}, testThermalTopic)

	// Readings as they come, until the encoder has started.
	for len(readPictureIndex(t, episode)) == 0 {
		if ctx.Err() != nil {
			t.Fatal("no pictures were recorded")
		}
		bridge.reading(time.Now(), values)
		time.Sleep(100 * time.Millisecond)
	}
	// The link stalls, then delivers what it held in one go.
	const burst, apart = 3, 500 * time.Millisecond
	time.Sleep(burst * apart)
	before := len(readPictureIndex(t, episode))
	oldest := time.Now().Add(-burst * apart)
	for i := 1; i <= burst; i++ {
		bridge.reading(oldest.Add(time.Duration(i)*apart), values)
	}
	waitUntil(t, "the burst's pictures to be recorded", func() bool { return len(readPictureIndex(t, episode)) == before+burst })
	recorded, whyNot, err := recording.stop(ctx)
	if err != nil || recorded == nil {
		t.Fatalf("stop = %+v, %q, %v", recorded, whyNot, err)
	}

	index := readPictureIndex(t, episode)
	picturesAreTimedByWhenTheirReadingsWereTaken(t, index)
	held := index[len(index)-burst:]
	if arrived := time.Duration(held[burst-1].AgentReceiptBootNanos - held[0].AgentReceiptBootNanos); arrived >= apart {
		t.Fatalf("the burst took %s to arrive; it proves nothing unless it arrives closer together than it was taken", arrived)
	}
	for i := 1; i < burst; i++ {
		if got := time.Duration(held[i].CanonicalEpisodeNanos - held[i-1].CanonicalEpisodeNanos); got != apart {
			t.Errorf("burst pictures %d and %d are %s apart in the recording, want the %s their readings were taken apart", i-1, i, got, apart)
		}
		if got := time.Duration(held[i].AgentCaptureRealtimeNanos - held[i-1].AgentCaptureRealtimeNanos); got != apart {
			t.Errorf("burst pictures %d and %d carry wall times %s apart, want %s", i-1, i, got, apart)
		}
	}
}
