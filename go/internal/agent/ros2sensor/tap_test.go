package ros2sensor

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

func thermalChannel(id uint32, name string) *sensorlinkpb.SensorDescriptor {
	return &sensorlinkpb.SensorDescriptor{ChannelId: id, Name: name,
		Format: &sensorlinkpb.SensorDescriptor_Sensor{Sensor: &sensorlinkpb.SensorFormat{Schema: schemaThermalGrid, SampleBytes: 2}}}
}

// A tap is handed what the bridge builds for a channel whether or not any
// ROS 2 app is running to receive it: that is what lets a campaign record a
// sensor on a device with no ROS 2 app.
func TestATapReceivesEveryMessageWithNoROS2AppRunning(t *testing.T) {
	b, _ := testBridge() // no graphs: nothing to publish into
	now := time.Unix(1_700_000_000, 5_000)
	b.now = func() time.Time { return now }
	ch, err := b.OpenChannel("asset:7", "porch", thermalChannel(1, "thermal"))
	if err != nil {
		t.Fatal(err)
	}
	grid := gridOf(schemaThermalGrid)
	if topics := b.Topics(); len(topics) != 1 || topics[0] != (Topic{Name: "/sensorlink/porch/thermal", Type: "sensor_msgs/msg/Image", Grid: grid}) {
		t.Fatalf("topics = %+v", topics)
	}
	if grid == nil || grid.Width != 32 || grid.Height != 24 || grid.PerDegreeCelsius != 50 {
		t.Fatalf("the thermal schema's grid = %+v, want 32x24 values of degrees Celsius times 50", grid)
	}
	var got []Message
	remove := b.Tap(func(m Message) { got = append(got, m) })

	if !ch.WriteFrame(&sensorlink.SensorFrame{Seq: 1, Payload: make([]byte, gridOf(schemaThermalGrid).Bytes())}) {
		t.Fatal("the frame was not turned into a message")
	}
	if len(got) != 2 {
		t.Fatalf("tapped %d messages, want the timing and the reading", len(got))
	}
	timing, reading := got[0], got[1]
	if timing.Topic != TimingTopic("/sensorlink/porch/thermal") || timing.Type != TimingType {
		t.Fatalf("timing = %s (%s)", timing.Topic, timing.Type)
	}
	if reading.Topic != "/sensorlink/porch/thermal" || reading.Type != "sensor_msgs/msg/Image" {
		t.Fatalf("reading = %s (%s)", reading.Topic, reading.Type)
	}
	// A grid reading carries its layout and its values as sent; timing does not.
	if reading.Grid != grid || len(reading.Values) != grid.Bytes() || timing.Grid != nil || timing.Values != nil {
		t.Fatalf("reading grid %+v with %d value bytes; timing grid %+v", reading.Grid, len(reading.Values), timing.Grid)
	}
	for _, m := range got {
		// An unstamped frame is placed at its arrival.
		if !m.Taken.Equal(now) || !m.Arrival.Equal(now) || len(m.Data) < 4 {
			t.Fatalf("%s: taken %v, arrival %v, %d bytes", m.Topic, m.Taken, m.Arrival, len(m.Data))
		}
	}

	// A frame that cannot be turned into a message reaches no tap.
	ch.WriteFrame(&sensorlink.SensorFrame{Seq: 2, Payload: []byte{1, 2, 3}})
	if len(got) != 2 {
		t.Fatalf("a malformed frame was tapped: %d messages", len(got))
	}

	remove()
	ch.WriteFrame(&sensorlink.SensorFrame{Seq: 3, Payload: make([]byte, gridOf(schemaThermalGrid).Bytes())})
	if len(got) != 2 {
		t.Fatalf("a removed tap still received messages: %d", len(got))
	}
	_ = ch.Close()
	if topics := b.Topics(); len(topics) != 0 {
		t.Fatalf("a closed channel is still listed: %+v", topics)
	}
}

// Readings batched into one frame are each tapped with their own time.
func TestATapSeesEachReadingAtTheTimeItWasTaken(t *testing.T) {
	b, _ := testBridge()
	now := time.Unix(1_700_000_000, 0)
	b.now = func() time.Time { return now }
	d := temperatureChannel(3, "temperature")
	d.GetSensor().RateHz = 50
	ch, _ := b.OpenChannel("asset:7", "porch", d)
	var taken []time.Time
	defer b.Tap(func(m Message) {
		if m.Topic == ch.Topic() {
			taken = append(taken, m.Taken)
		}
	})()
	ch.WriteFrame(&sensorlink.SensorFrame{Payload: f32le(20, 21)})
	if len(taken) != 2 || taken[1].Sub(taken[0]) != 20*time.Millisecond {
		t.Fatalf("taken = %v", taken)
	}
}

func TestBridgeTopicsAreToldApartByName(t *testing.T) {
	for topic, want := range map[string]bool{"/sensorlink/porch/thermal": true, "/sensorlink/porch/thermal/timing": true, "/scan": false, "/sensorlinked": false} {
		if IsBridgeTopic(topic) != want {
			t.Fatalf("IsBridgeTopic(%q) = %v", topic, !want)
		}
	}
}
