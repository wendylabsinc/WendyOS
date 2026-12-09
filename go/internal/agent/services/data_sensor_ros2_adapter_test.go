package services

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/foxglove/mcap/go/mcap"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

const (
	testThermalTopic    = "/sensorlink/porch/thermal"
	testThermalSourceID = "ros2:sensorlink:domain-0:/sensorlink/porch/thermal"
)

// porchBridge is a real sensor bridge that is never run, so it has joined no
// ROS 2 graph and has no writer, with a thermal camera and a thermometer open.
func porchBridge(t *testing.T) (bridge *ros2sensor.Bridge, thermal, temperature *ros2sensor.Channel) {
	t.Helper()
	bridge = ros2sensor.New(zap.NewNop(), nil, nil)
	open := func(id uint32, name, schema string, sampleBytes uint32) *ros2sensor.Channel {
		ch, err := bridge.OpenChannel("asset:7", "porch", &sensorlinkpb.SensorDescriptor{ChannelId: id, Name: name,
			Format: &sensorlinkpb.SensorDescriptor_Sensor{Sensor: &sensorlinkpb.SensorFormat{Schema: schema, SampleBytes: sampleBytes}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ch.Close() })
		return ch
	}
	return bridge, open(1, "thermal", "dev.wendy.mlx90642.celsius-times50.v1", 2), open(2, "temperature", "wendy.temperature.celsius.f32le.v1", 4)
}

func TestSensorBridgeChannelsAreROS2Sources(t *testing.T) {
	bridge, _, _ := porchBridge(t)
	sources := newSensorROS2DataAdapter(bridge).Discover(context.Background())
	if len(sources) != 2 {
		t.Fatalf("sources = %+v", sources)
	}
	thermal, ok := sourceByID(sources, testThermalSourceID)
	if !ok || thermal.Kind != "ros2" || !thermal.Healthy || thermal.Name != testThermalTopic || thermal.Detail != "sensor_msgs/msg/Image" || thermal.ClockDomain != ros2ClockDomain {
		t.Fatalf("thermal source = %+v", thermal)
	}
	if _, topic, ok := data.ParseROS2SourceID(thermal.ID); !ok || topic != testThermalTopic {
		t.Fatalf("%s does not name its topic", thermal.ID)
	}
}

// The point of the recorder: a campaign records a SensorLink sensor on a
// device where no ROS 2 app is running.
func TestSensorBridgeRecordingWithNoROS2Graph(t *testing.T) {
	bridge, thermalChannel, temperatureChannel := porchBridge(t)
	adapter := newSensorROS2DataAdapter(bridge)
	thermal, _ := sourceByID(adapter.Discover(context.Background()), testThermalSourceID)
	episode := t.TempDir()
	selected := []data.Source{{ID: "camera:front", Kind: "camera"}, thermal, {ID: "ros2:rmw_cyclonedds_cpp:domain-42", Kind: "ros2"}}

	before := time.Now()
	capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "episode-test", Directory: episode}, selected)
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	grid := make([]byte, 1536)
	for i := 0; i < 3; i++ {
		if !thermalChannel.WriteFrame(&sensorlink.SensorFrame{Seq: uint32(i), Payload: grid}) {
			t.Fatal("thermal frame was not turned into a message")
		}
	}
	temperatureChannel.WriteFrame(&sensorlink.SensorFrame{Payload: []byte{0, 0, 0xa0, 0x41}}) // not selected
	results, err := capture.Stop(context.Background())
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	if again, err := capture.Stop(context.Background()); err != nil || len(again) != len(results) {
		t.Fatalf("second Stop = %+v, %v", again, err)
	}
	thermalChannel.WriteFrame(&sensorlink.SensorFrame{Seq: 9, Payload: grid}) // after the episode: not recorded

	if len(results) != 1 || results[0].SourceID != testThermalSourceID || results[0].Count != 3 || len(results[0].Mappings) != 1 {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Drops != nil || results[0].DropAccounting != "unavailable" {
		t.Fatalf("drops = %v (%s)", results[0].Drops, results[0].DropAccounting)
	}
	if mapping := results[0].Mappings[0]; mapping.SourceClockDomain != "ROSBAG2_STORAGE_TIME" || mapping.CanonicalClock != "CLOCK_BOOTTIME" || mapping.Samples == 0 {
		t.Fatalf("mapping = %+v", mapping)
	}

	key := safeCaptureName("ros2:sensorlink:domain-0")
	bag := filepath.Join(episode, "ros2", key, key+"_0.mcap")
	f, err := os.Open(bag)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := mcap.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	info, err := reader.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Profile != "ros2" {
		t.Fatalf("profile = %q", info.Header.Profile)
	}
	definitions := map[string]string{}
	for _, schema := range info.Schemas {
		if schema.Encoding != "ros2msg" {
			t.Fatalf("schema %s has encoding %q", schema.Name, schema.Encoding)
		}
		definitions[schema.Name] = string(schema.Data)
	}
	if len(definitions) != 2 || !strings.Contains(definitions["sensor_msgs/msg/Image"], "uint8[] data") || !strings.Contains(definitions["diagnostic_msgs/msg/DiagnosticArray"], "MSG: diagnostic_msgs/KeyValue") {
		t.Fatalf("schemas = %v", definitions)
	}
	types := map[string]string{}
	for _, channel := range info.Channels {
		if channel.MessageEncoding != "cdr" {
			t.Fatalf("channel %s has message encoding %q", channel.Topic, channel.MessageEncoding)
		}
		types[channel.Topic] = info.Schemas[channel.SchemaID].Name
	}
	if len(types) != 2 || types[testThermalTopic] != "sensor_msgs/msg/Image" || types[testThermalTopic+"/timing"] != "diagnostic_msgs/msg/DiagnosticArray" {
		t.Fatalf("channels = %v", types)
	}
	it, err := reader.Messages()
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]uint64{}
	var first, last uint64
	for {
		_, channel, message, err := it.NextInto(nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		counts[channel.Topic]++
		// An unstamped frame is placed at its arrival, so both times are the
		// moment it was written, on the device's wall clock.
		if message.PublishTime != message.LogTime || message.LogTime < uint64(before.UnixNano()) || message.LogTime > uint64(after.UnixNano()) {
			t.Fatalf("%s: publish %d, log %d, outside %d..%d", channel.Topic, message.PublishTime, message.LogTime, before.UnixNano(), after.UnixNano())
		}
		if channel.Topic == testThermalTopic && len(message.Data) < len(grid) {
			t.Fatalf("an image of %d bytes cannot hold the grid", len(message.Data))
		}
		if first == 0 || message.LogTime < first {
			first = message.LogTime
		}
		last = max(last, message.LogTime)
	}
	if len(counts) != 2 || counts[testThermalTopic] != 3 || counts[testThermalTopic+"/timing"] != 3 {
		t.Fatalf("message counts = %v", counts)
	}

	// rosbag2 reads the folder through metadata.yaml.
	raw, err := os.ReadFile(filepath.Join(episode, "ros2", key, "metadata.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Bag struct {
			Version           int    `yaml:"version"`
			StorageIdentifier string `yaml:"storage_identifier"`
			Duration          struct {
				Nanoseconds int64 `yaml:"nanoseconds"`
			} `yaml:"duration"`
			StartingTime struct {
				Nanoseconds int64 `yaml:"nanoseconds_since_epoch"`
			} `yaml:"starting_time"`
			MessageCount uint64 `yaml:"message_count"`
			Topics       []struct {
				Metadata struct {
					Name, Type          string
					SerializationFormat string `yaml:"serialization_format"`
				} `yaml:"topic_metadata"`
				MessageCount uint64 `yaml:"message_count"`
			} `yaml:"topics_with_message_count"`
			RelativeFilePaths []string `yaml:"relative_file_paths"`
			Files             []struct {
				Path         string `yaml:"path"`
				MessageCount uint64 `yaml:"message_count"`
			} `yaml:"files"`
		} `yaml:"rosbag2_bagfile_information"`
	}
	if err := yaml.Unmarshal(raw, &metadata); err != nil {
		t.Fatalf("metadata.yaml: %v\n%s", err, raw)
	}
	m := metadata.Bag
	if m.Version != 5 || m.StorageIdentifier != "mcap" || m.MessageCount != 6 || len(m.Topics) != 2 {
		t.Fatalf("metadata = %+v", m)
	}
	if m.StartingTime.Nanoseconds != int64(first) || m.Duration.Nanoseconds != int64(last-first) {
		t.Fatalf("starts %d for %d, want %d for %d", m.StartingTime.Nanoseconds, m.Duration.Nanoseconds, first, last-first)
	}
	for _, topic := range m.Topics {
		if topic.MessageCount != counts[topic.Metadata.Name] || topic.Metadata.Type != types[topic.Metadata.Name] || topic.Metadata.SerializationFormat != "cdr" {
			t.Fatalf("topic = %+v", topic)
		}
	}
	if len(m.RelativeFilePaths) != 1 || m.RelativeFilePaths[0] != key+"_0.mcap" || len(m.Files) != 1 || m.Files[0].Path != key+"_0.mcap" || m.Files[0].MessageCount != 6 {
		t.Fatalf("files = %v, %+v", m.RelativeFilePaths, m.Files)
	}

	// The clock samples sit where the viewer looks for a bag's: beside its
	// folder, under the same name.
	clock, err := os.Open(filepath.Join(episode, "ros2", key+"-clock_samples.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer clock.Close()
	if line := bufio.NewScanner(clock); !line.Scan() || !strings.Contains(line.Text(), `"host_realtime_sandwich"`) {
		t.Fatalf("clock samples start with %q", line.Text())
	}
}

func TestSensorBridgeRecorderStartsOnlyForItsOwnSources(t *testing.T) {
	bridge, _, _ := porchBridge(t)
	episode := t.TempDir()
	capture, err := newSensorROS2DataAdapter(bridge).Start(context.Background(), data.CaptureSession{ID: "e", Directory: episode},
		[]data.Source{{ID: "camera:front"}, {ID: "ros2:rmw_cyclonedds_cpp:domain-42:/scan"}})
	if err != nil || capture != nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	if entries, _ := os.ReadDir(episode); len(entries) != 0 {
		t.Fatalf("an episode with no sensor topic got files: %v", entries)
	}
}

// bridgeTopicsRuntime is a ROS 2 graph of an app the sensor bridge publishes
// into: `ros2 topic list` there shows the bridge's topics beside the app's.
func bridgeTopicsRuntime() *recordingROS2Runtime {
	runtime := newRecordingROS2Runtime(testSidecar())
	runtime.fakeROS2Runtime.execFn = func(ctx context.Context, opts ROS2ExecOptions, stdout, stderr io.Writer) (int, error) {
		if strings.Join(opts.Args, " ") == "topic list -t" {
			_, _ = io.WriteString(stdout, testROS2TopicList+testThermalTopic+" [sensor_msgs/msg/Image]\n"+testThermalTopic+"/timing [diagnostic_msgs/msg/DiagnosticArray]\n")
			return 0, nil
		}
		return runtime.exec(ctx, opts, stdout, stderr)
	}
	return runtime
}

// A bridge topic belongs to the bridge recorder. With an app running the
// rosbag2 recorder sees the same topic on the app's graph; it must neither
// offer it as a source nor record it into the domain's bag a second time.
func TestROS2RecorderLeavesBridgeTopicsToTheBridgeRecorder(t *testing.T) {
	runtime := bridgeTopicsRuntime()
	adapter := testAdapter(t, runtime)
	sources := adapter.Discover(context.Background())
	for _, source := range sources {
		if _, topic, _ := data.ParseROS2SourceID(source.ID); ros2sensor.IsBridgeTopic(topic) {
			t.Fatalf("the rosbag2 recorder offers bridge topic %s", source.ID)
		}
	}
	domain, ok := sourceByID(sources, "ros2:rmw_cyclonedds_cpp:domain-42")
	if !ok || !strings.Contains(domain.Detail, "4 topics") {
		t.Fatalf("domain source = %+v", domain)
	}
	chatter, _ := sourceByID(sources, "ros2:rmw_cyclonedds_cpp:domain-42:/chatter")
	bridgeSource := data.Source{ID: testThermalSourceID, Kind: "ros2", Healthy: true}

	// The default episode selects everything: the domain, its topics and the
	// bridge's. The domain's bag leaves the bridge's topics out.
	results, _ := startROS2Capture(t, adapter, []data.Source{domain, chatter, bridgeSource})
	recorded := runtime.recorded()
	if len(recorded) != 1 || strings.Join(recorded[0][4:], " ") != "-a -x ^/(sensorlink|wendy_device)/.*" {
		t.Fatalf("recorded %v", recorded)
	}
	for _, result := range results {
		if result.SourceID == testThermalSourceID {
			t.Fatal("the rosbag2 recorder reported the bridge's source")
		}
	}

	// Named topics never include a bridge topic, so nothing is excluded.
	startROS2Capture(t, adapter, []data.Source{chatter, bridgeSource})
	if recorded := runtime.recorded(); len(recorded) != 2 || strings.Join(recorded[1][4:], " ") != "/chatter" {
		t.Fatalf("recorded %v", recorded)
	}

	// Only a bridge topic selected: no rosbag2 recorder at all.
	capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "e", Directory: t.TempDir()}, []data.Source{bridgeSource})
	if err != nil || capture != nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	if recorded := runtime.recorded(); len(recorded) != 2 {
		t.Fatalf("a bridge topic started a rosbag2 recorder: %v", recorded)
	}
}

// A campaign that names a bridge topic gets the bridge recorder's source, and
// only that one, although a running app's graph carries the same topic.
func TestCampaignBridgeTopicResolvesToTheBridgeRecorder(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	service.addAdapter(testAdapter(t, bridgeTopicsRuntime()))
	bridge, _, _ := porchBridge(t)
	service.SetSensorBridge(bridge)

	ids, _, _, err := manager.ResolveCampaignSources(data.Campaign{Sources: []data.CampaignSource{{ROS2: testThermalTopic}}})
	if err != nil {
		t.Fatal(err)
	}
	// Every campaign also records its applications; only the ROS 2 sources
	// are in question here.
	ids = slices.DeleteFunc(ids, func(id string) bool { return !strings.HasPrefix(id, data.ROS2SourcePrefix) })
	if len(ids) != 1 || ids[0] != testThermalSourceID {
		t.Fatalf("resolved %v, want only %s", ids, testThermalSourceID)
	}
	var owners int
	for _, adapter := range service.adapterSnapshot() {
		capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "e", Directory: t.TempDir()}, []data.Source{{ID: ids[0], Kind: "ros2"}})
		if err != nil {
			t.Fatal(err)
		}
		if capture == nil {
			continue
		}
		owners++
		if _, ok := capture.(*sensorROS2Capture); !ok {
			t.Fatalf("%T records the bridge topic", capture)
		}
		_, _ = capture.Stop(context.Background())
	}
	if owners != 1 {
		t.Fatalf("%d adapters record the bridge topic, want 1", owners)
	}
}
