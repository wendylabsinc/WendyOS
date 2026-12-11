package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/foxglove/mcap/go/mcap"
	"gopkg.in/yaml.v3"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
)

// The sensor bridge turns sensor channels, of paired SensorLink sources and
// of sensors attached to this device, into ROS 2 messages and
// publishes them inside the running ROS 2 apps. This adapter records the same
// messages in the agent itself, so a campaign can record a sensor whether or
// not a ROS 2 app is running: the rosbag2 recorder of data_ros2_adapter.go
// needs an app's graph to join, and the bridge has none to publish in when no
// app runs.
//
// A bridge topic is a `ros2` source like a topic on an app's graph, and its
// identifier has the same grammar with the bridge in the place of the
// middleware: "ros2:sensorlink:domain-0:/sensorlink/<source>/<channel>", or
// ".../wendy_device/<device>/<channel>" for a sensor attached here. So a
// campaign names it the way it names any topic, the episode holds its bag
// where it holds any other (ros2/<key>/), and the viewer and the manifest need
// no second case. The domain number means nothing here; the grammar asks for
// one.

// sensorBridgeRMW stands where a source identifier names the middleware.
const sensorBridgeRMW = "sensorlink"

// sensorBridgeExcludeRegex is what `ros2 bag record -x` is given to leave the
// bridge's topics out of an app graph's bag. It is anchored at both ends
// because rosbag2 has matched the whole name in some releases and searched
// within it in others.
const sensorBridgeExcludeRegex = ros2sensor.TopicsPattern

// sensorBridgeChunkBytes bounds what a recording loses when the agent stops
// without closing it: MCAP data reaches the file a chunk at a time.
const sensorBridgeChunkBytes = 64 << 10

var sensorBridgeDomainID = data.ROS2DomainSourceID(sensorBridgeRMW, 0)

func sensorBridgeSourceID(topic string) string {
	return data.ROS2TopicSourceID(sensorBridgeRMW, 0, topic)
}

// sensorBridgeTopic is the bridge topic a source identifier names, if it
// names one.
func sensorBridgeTopic(id string) (string, bool) {
	domain, topic, ok := data.ParseROS2SourceID(id)
	return topic, ok && domain == sensorBridgeDomainID && topic != ""
}

// sensorTopicBridge is the part of ros2sensor.Bridge the recorder uses.
type sensorTopicBridge interface {
	Topics() []ros2sensor.Topic
	Tap(func(ros2sensor.Message)) (remove func())
}

type sensorROS2DataAdapter struct {
	bridge sensorTopicBridge
	// pictures records the picture a source asks for beside or instead of
	// its data (data_sensor_picture.go).
	pictures *sensorPictures
	// clock reads the wall clock the bridge stamps messages on against the
	// episode's clock. Tests replace it.
	clock func() (data.ClockSample, error)
	// preRollLimitBytes is sensorPreRollLimitBytes; tests lower it.
	preRollLimitBytes int

	// armed holds the pre-roll of each armed campaign that names a bridge
	// topic, by campaign key, from Arm until Disarm or the campaign's next
	// episode (data_sensor_preroll.go).
	armedMu sync.Mutex
	armed   map[string]*armedSensorCampaign
}

func newSensorROS2DataAdapter(bridge sensorTopicBridge) dataCaptureAdapter {
	return &sensorROS2DataAdapter{bridge: bridge, pictures: &sensorPictures{bridge: bridge}, clock: data.CaptureUTCClockSample, preRollLimitBytes: sensorPreRollLimitBytes}
}

// Discover lists one source per open sensor channel. The channel's timing
// topic is not a source of its own: it is recorded with the channel.
func (a *sensorROS2DataAdapter) Discover(context.Context) []data.Source {
	topics := a.bridge.Topics()
	sources := make([]data.Source, 0, len(topics))
	for _, topic := range topics {
		sources = append(sources, data.Source{
			ID:          sensorBridgeSourceID(topic.Name),
			Kind:        "ros2",
			ClockDomain: ros2ClockDomain,
			Healthy:     true,
			Detail:      topic.Type,
			Name:        topic.Name,
		})
	}
	return sources
}

// Start records the selected bridge topics as each source's capture block
// says: its readings as they are (the default), a picture of them, or both.
// A source that asks only for a picture that cannot be made here keeps its
// data instead, and its result says so. The data of a campaign that was armed
// opens with the pre-roll kept for it.
func (a *sensorROS2DataAdapter) Start(ctx context.Context, session data.CaptureSession, selected []data.Source) (runningDataCapture, error) {
	armed := a.takeArmed(session.CampaignKey)
	var kept, pictured []data.Source
	notes := map[string]string{}
	for _, source := range selected {
		topic, ok := sensorBridgeTopic(source.ID)
		if !ok {
			continue
		}
		whyNot := ""
		if source.Capture.StoresPicture() {
			if whyNot = a.pictures.whyNotRendered(topic); whyNot == "" {
				pictured = append(pictured, source)
				if armed != nil {
					notes[source.ID] = sensorPictureHasNoPreRoll
				}
			} else {
				notes[source.ID] = "picture not recorded: " + whyNot
			}
		}
		if source.Capture.StoresData() || whyNot != "" {
			kept = append(kept, source)
		}
	}
	if len(kept) == 0 {
		armed.release()
	}
	if len(kept)+len(pictured) == 0 {
		return nil, nil
	}
	capture := &sensorPicturedCapture{notes: notes}
	if len(kept) > 0 {
		var err error
		if capture.bag, err = a.startBag(session, kept, armed); err != nil {
			armed.release()
			if !session.ContinueOnSourceError || ctx.Err() != nil {
				return nil, err
			}
			for _, source := range kept {
				if source.Capture.StoresPicture() && notes[source.ID] == "" {
					notes[source.ID] = "readings not captured: " + err.Error()
				} else {
					capture.stopResult = append(capture.stopResult, data.SourceStartFailure(source, err))
				}
			}
		}
	}
	if capture.bag != nil && len(pictured) == 0 && len(notes) == 0 {
		return capture.bag, nil
	}
	for _, source := range pictured {
		topic, _ := sensorBridgeTopic(source.ID)
		capture.pictures = append(capture.pictures, a.pictures.record(session, source, topic))
	}
	return capture, nil
}

// startBag records every one of sources' topics, and the timing topic of
// each, into one MCAP file for the episode. The pre-roll of armed, when the
// campaign has one, is written first and the recording goes on from it.
func (a *sensorROS2DataAdapter) startBag(session data.CaptureSession, sources []data.Source, armed *armedSensorCampaign) (*sensorROS2Capture, error) {
	c := &sensorROS2Capture{session: session, sources: sources, topics: map[string]bool{}, channels: map[string]*sensorROS2Channel{}, schemas: map[string]uint16{}, clock: a.clock, samplerStop: make(chan struct{}), samplerDone: make(chan struct{})}
	for _, source := range sources {
		topic, _ := sensorBridgeTopic(source.ID)
		c.topics[topic] = true
	}
	// The same layout as the rosbag2 recorder, which the seal and the viewer
	// read back: the bag in ros2/<key>/, its clock samples beside that folder.
	key := safeCaptureName(sensorBridgeDomainID)
	c.directory = filepath.Join(session.Directory, "ros2", key)
	c.bagName = key + "_0.mcap"
	if err := os.MkdirAll(c.directory, 0o750); err != nil {
		return nil, err
	}
	var err error
	if c.clockFile, err = os.OpenFile(c.directory+"-clock_samples.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640); err != nil {
		return nil, err
	}
	if c.file, err = os.OpenFile(filepath.Join(c.directory, c.bagName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640); err != nil {
		return nil, errors.Join(err, c.clockFile.Close())
	}
	c.started = time.Now()
	c.writer, err = mcap.NewWriter(c.file, &mcap.WriterOptions{Chunked: true, ChunkSize: sensorBridgeChunkBytes, Compression: mcap.CompressionNone, IncludeCRC: true})
	if err == nil {
		err = c.writer.WriteHeader(&mcap.Header{Profile: "ros2", Library: "wendy-agent"})
	}
	// Channels open now are declared up front, so a sensor that sent nothing
	// during the episode is in the bag with a count of zero rather than
	// missing from it.
	for _, topic := range a.bridge.Topics() {
		if err == nil && c.topics[topic.Name] {
			_, err = c.channel(topic.Name, topic.Type)
			if err == nil {
				_, err = c.channel(ros2sensor.TimingTopic(topic.Name), ros2sensor.TimingType)
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, c.file.Close(), c.clockFile.Close())
	}
	c.placeTrigger()
	if armed != nil {
		armed.handOver(c)
	} else {
		c.remove = a.bridge.Tap(c.record)
	}
	go c.sampleClock()
	return c, nil
}

// sensorROS2Channel is one topic of the recording.
type sensorROS2Channel struct {
	id       uint16
	rosType  string
	messages uint64
	// earliest is when the first of the recorded messages was taken, in
	// nanoseconds since the epoch, and preRoll how many of them were taken
	// before the trigger and came out of the campaign's pre-roll.
	earliest int64
	preRoll  uint64
}

type sensorROS2Capture struct {
	session   data.CaptureSession
	sources   []data.Source
	topics    map[string]bool
	directory string
	bagName   string
	remove    func()

	mu       sync.Mutex
	file     *os.File
	writer   *mcap.Writer
	closed   bool
	schemas  map[string]uint16
	channels map[string]*sensorROS2Channel
	// started is when recording began; first and last are the earliest and
	// latest arrival recorded, in nanoseconds since the epoch.
	started     time.Time
	first, last int64
	messages    uint64
	writeErr    error

	// trigger is the episode's trigger on the wall clock the messages are
	// stamped on. triggerKnown is false when it could only be taken as the
	// moment recording began.
	trigger      int64
	triggerKnown bool
	// preRoll says what the campaign's pre-roll held, nil for a recording
	// that began with none.
	preRoll *sensorPreRollReport

	clock                    func() (data.ClockSample, error)
	clockFile                *os.File
	samplerStop, samplerDone chan struct{}
	clockSamples             uint64
	clockMaxError            int64

	stopOnce   sync.Once
	stopResult []data.CaptureResult
	stopErr    error
}

// channel returns the recording's channel for a topic, writing its schema and
// channel records the first time. The caller holds c.mu or is alone.
func (c *sensorROS2Capture) channel(topic, rosType string) (*sensorROS2Channel, error) {
	if ch := c.channels[topic]; ch != nil {
		return ch, nil
	}
	schema, ok := c.schemas[rosType]
	if !ok {
		definition, known := ros2sensor.MessageDefinition(rosType)
		if !known {
			return nil, fmt.Errorf("no message definition for %s", rosType)
		}
		schema = uint16(len(c.schemas) + 1)
		if err := c.writer.WriteSchema(&mcap.Schema{ID: schema, Name: rosType, Encoding: "ros2msg", Data: []byte(definition)}); err != nil {
			return nil, err
		}
		c.schemas[rosType] = schema
	}
	ch := &sensorROS2Channel{id: uint16(len(c.channels) + 1), rosType: rosType}
	if err := c.writer.WriteChannel(&mcap.Channel{ID: ch.id, SchemaID: schema, Topic: topic, MessageEncoding: "cdr", Metadata: map[string]string{"offered_qos_profiles": ""}}); err != nil {
		return nil, err
	}
	c.channels[topic] = ch
	return ch, nil
}

// sensorTopicsSelect reports whether a message is of one of topics or of the
// timing topic of one.
func sensorTopicsSelect(topics map[string]bool, m ros2sensor.Message) bool {
	return topics[m.Topic] || (m.Type == ros2sensor.TimingType && topics[strings.TrimSuffix(m.Topic, ros2sensor.TimingTopic(""))])
}

// record is the bridge tap: it writes a message of a selected topic, or of
// its timing topic, into the bag.
func (c *sensorROS2Capture) record(m ros2sensor.Message) {
	if !sensorTopicsSelect(c.topics, m) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.write(m)
	}
}

// write puts one message into the bag, logged at its arrival on the device's
// clock and published at the time its reading was taken. The caller holds
// c.mu.
func (c *sensorROS2Capture) write(m ros2sensor.Message) {
	ch, err := c.channel(m.Topic, m.Type)
	if err == nil {
		arrival, taken := m.Arrival.UnixNano(), m.Taken.UnixNano()
		err = c.writer.WriteMessage(&mcap.Message{ChannelID: ch.id, Sequence: uint32(ch.messages), LogTime: uint64(arrival), PublishTime: uint64(taken), Data: m.Data})
		if err == nil {
			if ch.messages == 0 || taken < ch.earliest {
				ch.earliest = taken
			}
			ch.messages++
			c.messages++
			if c.first == 0 || arrival < c.first {
				c.first = arrival
			}
			c.last = max(c.last, arrival)
		}
	}
	if err != nil && c.writeErr == nil {
		c.writeErr = fmt.Errorf("recording %s: %w", m.Topic, err)
	}
}

// sensorClockSampleInterval is how often the wall clock the messages are
// logged on is read against the episode's clock, while recording and while
// armed.
const sensorClockSampleInterval = time.Second

// clockSampleBootNanos is the moment a clock sample was taken, on the
// episode's clock.
func clockSampleBootNanos(sample data.ClockSample) int64 {
	return sample.BootBeforeNanos + (sample.BootAfterNanos-sample.BootBeforeNanos)/2
}

// triggerWallNanos places a trigger stamped on the episode's clock on the wall
// clock that clock samples. known is false when it could only be taken as now.
func triggerWallNanos(clock func() (data.ClockSample, error), requestBootNanos int64) (trigger int64, known bool) {
	sample, err := clock()
	if err != nil {
		return time.Now().UnixNano(), false
	}
	if requestBootNanos <= 0 {
		return sample.TargetNanos, false
	}
	return sample.TargetNanos - (clockSampleBootNanos(sample) - requestBootNanos), true
}

// placeTrigger works out where the episode's trigger stands on the wall clock
// the messages are stamped on.
func (c *sensorROS2Capture) placeTrigger() {
	c.trigger, c.triggerKnown = triggerWallNanos(c.clock, c.session.RequestBootNanos)
}

// writeClockSample adds one row to the clock samples. Only one goroutine
// writes them at a time.
func (c *sensorROS2Capture) writeClockSample(sample data.ClockSample) {
	row, _ := json.Marshal(struct {
		Kind         string           `json:"kind"`
		EpisodeNanos int64            `json:"episode_nanos"`
		Sample       data.ClockSample `json:"sample"`
	}{"host_realtime_sandwich", clockSampleBootNanos(sample) - c.session.RequestBootNanos, sample})
	if _, err := c.clockFile.Write(append(row, '\n')); err == nil {
		c.clockSamples++
		c.clockMaxError = max(c.clockMaxError, (sample.BootAfterNanos-sample.BootBeforeNanos+1)/2)
	}
}

// sampleClock writes, once a second, what the rosbag2 recorder writes beside
// its bag: where the wall clock the messages are logged on stands against the
// episode's clock. The viewer places a bag on the episode's timeline with it.
func (c *sensorROS2Capture) sampleClock() {
	defer close(c.samplerDone)
	ticker := time.NewTicker(sensorClockSampleInterval)
	defer ticker.Stop()
	for {
		if sample, err := c.clock(); err == nil {
			c.writeClockSample(sample)
		}
		select {
		case <-c.samplerStop:
			return
		case <-ticker.C:
		}
	}
}

func (c *sensorROS2Capture) Stop(context.Context) ([]data.CaptureResult, error) {
	c.stopOnce.Do(func() {
		c.remove()
		close(c.samplerStop)
		<-c.samplerDone
		c.mu.Lock()
		defer c.mu.Unlock()
		c.closed = true
		c.stopErr = errors.Join(c.writeErr, c.writer.Close(), c.file.Sync(), c.file.Close(), c.clockFile.Sync(), c.clockFile.Close(), c.writeMetadata())
		mapping := data.ClockMapping{ID: "ros-host-realtime-sandwich-1", SourceClockDomain: "ROSBAG2_STORAGE_TIME", CanonicalClock: "CLOCK_BOOTTIME", MaxErrorNanos: c.clockMaxError, Samples: c.clockSamples, Algorithm: "sampled-realtime-boottime-sandwich-v1"}
		// One result per selected topic, as the rosbag2 recorder reports, and
		// with the number of readings recorded for it. Drops stay unaccounted:
		// what a source sent and this device never received is not known here.
		for _, source := range c.sources {
			result := data.CaptureResult{SourceID: source.ID, DropAccounting: "unavailable", Mappings: []data.ClockMapping{mapping}}
			topic, _ := sensorBridgeTopic(source.ID)
			ch := c.channels[topic]
			if ch != nil {
				result.Count = ch.messages
				if c.triggerKnown && ch.messages > 0 {
					offset := ch.earliest - c.trigger
					result.ActualOffset = &offset
				}
			}
			if c.preRoll != nil {
				result.SourceDetail = strings.TrimSpace(source.Detail + " (" + c.preRoll.note(ch, c.trigger) + ")")
			}
			c.stopResult = append(c.stopResult, result)
		}
	})
	return c.stopResult, c.stopErr
}

// rosbag2Metadata is the metadata.yaml rosbag2 keeps beside a bag's storage
// file. `ros2 bag info` and `ros2 bag play` open a bag folder through it.
// Version 5 is what ROS 2 Humble writes, and later releases read it.
type rosbag2Metadata struct {
	Version           int             `yaml:"version"`
	StorageIdentifier string          `yaml:"storage_identifier"`
	Duration          rosbag2Duration `yaml:"duration"`
	StartingTime      rosbag2Time     `yaml:"starting_time"`
	MessageCount      uint64          `yaml:"message_count"`
	Topics            []rosbag2Topic  `yaml:"topics_with_message_count"`
	CompressionFormat string          `yaml:"compression_format"`
	CompressionMode   string          `yaml:"compression_mode"`
	RelativeFilePaths []string        `yaml:"relative_file_paths"`
	Files             []rosbag2File   `yaml:"files"`
}

type rosbag2Duration struct {
	Nanoseconds int64 `yaml:"nanoseconds"`
}

type rosbag2Time struct {
	NanosecondsSinceEpoch int64 `yaml:"nanoseconds_since_epoch"`
}

type rosbag2Topic struct {
	Metadata struct {
		Name                string `yaml:"name"`
		Type                string `yaml:"type"`
		SerializationFormat string `yaml:"serialization_format"`
		OfferedQoSProfiles  string `yaml:"offered_qos_profiles"`
	} `yaml:"topic_metadata"`
	MessageCount uint64 `yaml:"message_count"`
}

type rosbag2File struct {
	Path         string          `yaml:"path"`
	StartingTime rosbag2Time     `yaml:"starting_time"`
	Duration     rosbag2Duration `yaml:"duration"`
	MessageCount uint64          `yaml:"message_count"`
}

// writeMetadata writes the bag's metadata.yaml. The caller holds c.mu.
func (c *sensorROS2Capture) writeMetadata() error {
	start := c.first
	if c.messages == 0 {
		start = c.started.UnixNano()
	}
	span := rosbag2Duration{Nanoseconds: max(c.last-start, 0)}
	m := rosbag2Metadata{Version: 5, StorageIdentifier: "mcap", Duration: span, StartingTime: rosbag2Time{start}, MessageCount: c.messages,
		RelativeFilePaths: []string{c.bagName},
		Files:             []rosbag2File{{Path: c.bagName, StartingTime: rosbag2Time{start}, Duration: span, MessageCount: c.messages}}}
	names := make([]string, 0, len(c.channels))
	for name := range c.channels {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		topic := rosbag2Topic{MessageCount: c.channels[name].messages}
		topic.Metadata.Name, topic.Metadata.Type, topic.Metadata.SerializationFormat = name, c.channels[name].rosType, "cdr"
		m.Topics = append(m.Topics, topic)
	}
	raw, err := yaml.Marshal(struct {
		Bag rosbag2Metadata `yaml:"rosbag2_bagfile_information"`
	}{m})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.directory, "metadata.yaml"), raw, 0o640)
}
