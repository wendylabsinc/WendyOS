package ros2sensor

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
	"github.com/wendylabsinc/wendy/go/internal/rtps/cdr"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

func attachedGrid(key string) DeviceSensor {
	return DeviceSensor{Key: key, Device: "TC001 Max", Channel: "temperature", Schema: SchemaThermalGrid, Width: 256, Height: 192}
}

type image struct {
	stamp         time.Time
	frameID       string
	height, width uint32
	encoding      string
	step          uint32
	data          []byte
}

func decodeImage(t *testing.T, payload []byte) image {
	t.Helper()
	d, err := cdr.NewDecoder(payload)
	if err != nil {
		t.Fatal(err)
	}
	sec, _ := d.Int32()
	nanosec, _ := d.Uint32()
	var m image
	m.stamp = time.Unix(int64(sec), int64(nanosec))
	m.frameID, _ = d.String()
	m.height, _ = d.Uint32()
	m.width, _ = d.Uint32()
	m.encoding, _ = d.String()
	bigEndian, _ := d.Uint8()
	m.step, _ = d.Uint32()
	if m.data, err = d.Bytes(); err != nil || d.Remaining() != 0 || bigEndian != 0 {
		t.Fatalf("not one little-endian Image: %v, %d bytes left", err, d.Remaining())
	}
	return m
}

// A sensor attached to the device itself is a topic under its own prefix,
// with the grid size its source states and the scale its schema states, and
// each reading carries the time its source gives.
func TestADeviceSensorIsPublishedAtTheSizeItsSourceStates(t *testing.T) {
	b, d := testBridge(isolatedApp("robot", 4242, 17))
	arrival := time.Unix(1_700_000_010, 0)
	b.now = func() time.Time { return arrival }
	ch, err := b.OpenDeviceChannel(attachedGrid("by-path:usb-1-2.3-thermal"))
	if err != nil {
		t.Fatal(err)
	}
	const topic = "/wendy_device/tc001_max/temperature"
	if ch.Topic() != topic || !IsBridgeTopic(topic) || IsBridgeTopic("/device/tc001_max/temperature") {
		t.Fatalf("topic = %q", ch.Topic())
	}
	topics := b.Topics()
	if len(topics) != 1 || topics[0].Name != topic || topics[0].Type != "sensor_msgs/msg/Image" {
		t.Fatalf("topics = %+v", topics)
	}
	if g := topics[0].Grid; g == nil || g != ch.Grid() || g.Width != 256 || g.Height != 192 || g.PerDegreeCelsius != 50 || !g.HasNoReading || g.NoReading != -32768 {
		t.Fatalf("grid = %+v, want 256x192 values of degrees Celsius times 50 with -32768 for no reading", g)
	}
	b.reconcile(context.Background())
	leases := d.openLeases()
	if len(leases) != 1 {
		t.Fatalf("%d participants", len(leases))
	}
	writers := leases[0].open()
	if len(writers) != 1 || writers[0].pub != (rtps.Publication{Topic: "rt" + topic, Type: "sensor_msgs::msg::dds_::Image_"}) {
		t.Fatalf("writers = %+v", writers)
	}
	var tapped []Message
	defer b.Tap(func(m Message) { tapped = append(tapped, m) })()

	values := make([]byte, 256*192*2)
	for i := range values {
		values[i] = byte(i * 3)
	}
	taken := time.Unix(1_700_000_009, 250_000_000)
	if !ch.WriteReading(taken, 21901, values) {
		t.Fatal("the reading was not published")
	}
	if writers[0].count() != 1 {
		t.Fatalf("%d samples written", writers[0].count())
	}
	got := decodeImage(t, writers[0].samples[0])
	if !got.stamp.Equal(taken) || got.frameID != strings.TrimPrefix(topic, "/") {
		t.Fatalf("header = %v %q", got.stamp, got.frameID)
	}
	if got.height != 192 || got.width != 256 || got.encoding != "16SC1" || got.step != 512 || !bytes.Equal(got.data, values) {
		t.Fatalf("image %dx%d %s, step %d, %d bytes", got.width, got.height, got.encoding, got.step, len(got.data))
	}
	if len(tapped) != 2 || tapped[0].Topic != TimingTopic(topic) || tapped[1].Topic != topic {
		t.Fatalf("tapped %d messages", len(tapped))
	}
	reading := tapped[1]
	if !reading.Taken.Equal(taken) || !reading.Arrival.Equal(arrival) || reading.Grid == nil || reading.Grid.Width != 256 || len(reading.Values) != len(values) {
		t.Fatalf("tapped reading taken %v, arrived %v, grid %+v", reading.Taken, reading.Arrival, reading.Grid)
	}
	if timing := string(tapped[0].Data); !strings.Contains(timing, "21901") || !strings.Contains(timing, "AGENT_RECEIPT") {
		t.Fatal("the timing message does not carry the reading's number and say its time is the agent's receipt")
	}

	if ch.WriteReading(taken, 21902, values[:len(values)-2]) || writers[0].count() != 1 {
		t.Fatal("a reading that is not one grid was published")
	}
}

func TestADeviceSensorKeepsItsTopicAndASecondOneGetsItsOwn(t *testing.T) {
	b, _ := testBridge()
	first, err := b.OpenDeviceChannel(attachedGrid("by-path:usb-1-2.3-thermal"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.OpenDeviceChannel(attachedGrid("by-path:usb-1-2.4-thermal"))
	if err != nil {
		t.Fatal(err)
	}
	if first.Topic() == second.Topic() || second.Topic() != first.Topic()+"_2" {
		t.Fatalf("topics %q and %q", first.Topic(), second.Topic())
	}
	_ = first.Close()
	if topics := b.Topics(); len(topics) != 1 || topics[0].Name != second.Topic() {
		t.Fatalf("after the first is detached: %+v", topics)
	}
	again, err := b.OpenDeviceChannel(attachedGrid("by-path:usb-1-2.3-thermal"))
	if err != nil || again.Topic() != "/wendy_device/tc001_max/temperature" {
		t.Fatalf("attached again: %q, %v", again.Topic(), err)
	}
}

func TestADeviceSensorNeedsANameAndAGridItsSize(t *testing.T) {
	b, _ := testBridge()
	for name, sensor := range map[string]DeviceSensor{
		"a grid with no size": {Key: "k", Device: "cam", Channel: "temperature", Schema: SchemaThermalGrid},
		"no device name":      {Key: "k", Device: "--", Channel: "temperature", Schema: SchemaThermalGrid, Width: 4, Height: 3},
		"no channel name":     {Key: "k", Device: "cam", Schema: SchemaThermalGrid, Width: 4, Height: 3},
		"no identity":         {Device: "cam", Channel: "temperature", Schema: SchemaThermalGrid, Width: 4, Height: 3},
	} {
		if ch, err := b.OpenDeviceChannel(sensor); err == nil {
			t.Errorf("%s: opened as %s", name, ch.Topic())
		}
	}
	if topics := b.Topics(); len(topics) != 0 {
		t.Fatalf("refused sensors left topics: %+v", topics)
	}
}

// A SensorLink descriptor has nowhere to state a grid's size, so a paired
// source that names the sized-by-source schema is published as its bytes.
func TestAPairedSourceCannotStateAGridSize(t *testing.T) {
	enc := encodingFor(&sensorlinkpb.SensorFormat{Schema: SchemaThermalGrid, SampleBytes: 2}, "sensorlink/porch", "/sensorlink/porch/thermal")
	if enc.grid != nil || enc.rosType != rawBytes.rosType {
		t.Fatalf("published as %s with grid %+v", enc.rosType, enc.grid)
	}
}

func TestWantedSaysWhetherAReadingWouldReachAnyone(t *testing.T) {
	b, d := testBridge(isolatedApp("robot", 4242, 17))
	ch, err := b.OpenDeviceChannel(attachedGrid("by-path:usb-1-2.3-thermal"))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Wanted() {
		t.Fatal("wanted with no tap and no ROS 2 app joined")
	}
	b.reconcile(context.Background())
	writer := d.openLeases()[0].open()[0]
	if ch.Wanted() {
		t.Fatal("wanted by a ROS 2 app in which nothing subscribes")
	}
	writer.setMatched(1)
	if !ch.Wanted() {
		t.Fatal("not wanted while a ROS 2 subscriber is matched")
	}
	writer.setMatched(0)
	remove := b.Tap(func(Message) {})
	if !ch.Wanted() {
		t.Fatal("not wanted while a tap records")
	}
	remove()
	if ch.Wanted() {
		t.Fatal("wanted after the tap was removed")
	}
	writer.setMatched(1)
	_ = ch.Close()
	if ch.Wanted() {
		t.Fatal("a closed channel is wanted")
	}
}

func TestTheTopicsPatternMatchesExactlyTheBridgesTopics(t *testing.T) {
	pattern := regexp.MustCompile(TopicsPattern)
	for topic, want := range map[string]bool{
		"/sensorlink/porch/thermal":                  true,
		"/sensorlink/porch/thermal/timing":           true,
		"/wendy_device/tc001_max/temperature":        true,
		"/wendy_device/tc001_max/temperature/timing": true,
		"/camera/image_raw":                          false,
		"/device/tc001_max/temperature":              false,
		"/robot/sensorlink/porch":                    false,
	} {
		if pattern.MatchString(topic) != want || IsBridgeTopic(topic) != want {
			t.Errorf("%s: pattern %v, IsBridgeTopic %v, want %v", topic, pattern.MatchString(topic), IsBridgeTopic(topic), want)
		}
	}
}
