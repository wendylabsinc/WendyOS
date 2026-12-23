package services

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const (
	utTopic       = "/wendy_device/tc001_max/temperature"
	utTopicSource = "ros2:sensorlink:domain-0:" + utTopic
)

// utCounts is a temperature as the camera counts it: 1/64 kelvin.
func utCounts(celsius float64) uint16 { return uint16(math.Round((celsius + 273.15) * 64)) }

// utRawFrame is one thermal frame as the driver hands it on, at one
// temperature everywhere but for the pixels given.
func utRawFrame(sequence uint16, taken time.Time, everywhere uint16, pixels map[[2]int]uint16) usbthermal.RawFrame {
	const width, rows = 256, 192
	data := make([]byte, 2*rows*width*2)
	for i := rows * width * 2; i < len(data); i += 2 {
		binary.LittleEndian.PutUint16(data[i:], everywhere)
	}
	for at, counts := range pixels {
		binary.LittleEndian.PutUint16(data[(rows+at[1])*width*2+at[0]*2:], counts)
	}
	return usbthermal.RawFrame{Data: data, Width: width, Height: 2 * rows, BytesPerLine: width * 2, Sequence: sequence, Timestamp: taken}
}

// utSensors runs the temperatures of driver's cameras on a real bridge that
// has joined no ROS 2 graph, with the waits a test can afford.
func utSensors(t *testing.T, driver usbThermalDriver) (bridge *ros2sensor.Bridge, stop func()) {
	t.Helper()
	plug, wanted, idle := usbThermalPlugPoll, usbThermalWantedPoll, usbThermalIdleGrace
	usbThermalPlugPoll, usbThermalWantedPoll, usbThermalIdleGrace = 10*time.Millisecond, 10*time.Millisecond, 60*time.Millisecond
	bridge = ros2sensor.New(zap.NewNop(), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewUSBThermalSensors(zap.NewNop(), driver, bridge).Run(ctx)
	}()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the sensors did not stop")
		}
		usbThermalPlugPoll, usbThermalWantedPoll, usbThermalIdleGrace = plug, wanted, idle
	}
	t.Cleanup(stop)
	return bridge, stop
}

func utTopicOpen(bridge *ros2sensor.Bridge) *ros2sensor.Topic {
	for _, topic := range bridge.Topics() {
		if topic.Name == utTopic {
			return &topic
		}
	}
	return nil
}

// The temperatures of an attached camera are a topic of the sensor bridge,
// at the camera's size and the schema's scale, each reading with the time
// the driver took it at, and the camera runs only while something reads them.
func TestUSBThermalTemperaturesAreASensorTopicWhileAttached(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	bridge, stop := utSensors(t, driver)
	waitUntil(t, "the camera's temperatures to be a topic", func() bool { return utTopicOpen(bridge) != nil })
	topic := utTopicOpen(bridge)
	if topic.Type != "sensor_msgs/msg/Image" || topic.Grid == nil || topic.Grid.Width != 256 || topic.Grid.Height != 192 || topic.Grid.PerDegreeCelsius != 50 {
		t.Fatalf("topic = %+v, grid %+v", topic, topic.Grid)
	}
	time.Sleep(5 * usbThermalWantedPoll)
	if n := driver.rawSubscriptions() + driver.pictureSubscriptions(); n != 0 {
		t.Fatalf("a topic nobody reads keeps the camera running: %d subscriptions", n)
	}

	readings := make(chan ros2sensor.Message, 4)
	remove := bridge.Tap(func(m ros2sensor.Message) {
		if m.Topic == utTopic {
			m.Values = append([]byte(nil), m.Values...)
			readings <- m
		}
	})
	waitUntil(t, "a reader of the topic to start the camera", func() bool { return driver.rawSubscriptions() == 1 })
	if driver.pictureSubscriptions() != 0 {
		t.Fatal("a reader of the temperatures made the agent read the pictures")
	}

	taken := time.Now().Add(-25 * time.Millisecond)
	driver.raw <- utRawFrame(21901, taken, utCounts(24.5), map[[2]int]uint16{
		{0, 0}: utCounts(-40), {255, 191}: utCounts(550), {7, 3}: 0, {8, 3}: 0xFFFF, {9, 3}: 65000,
	})
	var reading ros2sensor.Message
	select {
	case reading = <-readings:
	case <-time.After(5 * time.Second):
		t.Fatal("the frame did not become a reading")
	}
	if !reading.Taken.Equal(taken) || reading.Grid == nil || len(reading.Values) != 256*192*2 {
		t.Fatalf("reading taken %v (driver: %v), grid %+v, %d bytes", reading.Taken, taken, reading.Grid, len(reading.Values))
	}
	value := func(x, y int) int16 { return int16(binary.LittleEndian.Uint16(reading.Values[(y*256+x)*2:])) }
	celsius := func(x, y int) float64 { return float64(value(x, y)) / reading.Grid.PerDegreeCelsius }
	// One count of the camera is 1/64 K and one value 1/50 degree, so a
	// value is within 0.01 degree of what the camera measured.
	for at, want := range map[[2]int]float64{{100, 100}: 24.5, {0, 0}: -40, {255, 191}: 550} {
		measured := usbthermal.CountsToCelsius(utCounts(want))
		if got := celsius(at[0], at[1]); math.Abs(got-measured) > 0.01 {
			t.Errorf("pixel %v reads %.3f degC, the camera measured %.4f", at, got, measured)
		}
	}
	if !reading.Grid.HasNoReading || value(7, 3) != reading.Grid.NoReading || value(8, 3) != reading.Grid.NoReading {
		t.Errorf("pixels with no reading are %d and %d, want %d", value(7, 3), value(8, 3), reading.Grid.NoReading)
	}
	if value(9, 3) != math.MaxInt16 {
		t.Errorf("a count past what a value holds reads %d, want the highest value", value(9, 3))
	}

	// The camera counts frames in 16 bits; the readings' numbers go on.
	numbered := make(chan string, 4)
	defer bridge.Tap(func(m ros2sensor.Message) {
		if m.Topic == ros2sensor.TimingTopic(utTopic) {
			numbered <- string(m.Data)
		}
	})()
	driver.raw <- utRawFrame(65535, time.Now(), utCounts(20), nil)
	driver.raw <- utRawFrame(0, time.Now(), utCounts(20), nil)
	for _, want := range []string{"65535", "65536"} {
		select {
		case timing := <-numbered:
			if !strings.Contains(timing, want) {
				t.Errorf("a reading's timing does not carry number %s", want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no timing message for reading %s", want)
		}
	}
	<-readings
	<-readings

	remove()
	if driver.rawSubscriptions() != 1 {
		t.Fatal("the camera was left while a reader still taps the bridge")
	}

	// Unplugged, the topic goes; plugged in again, it is back under its name.
	driver.plug()
	waitUntil(t, "the unplugged camera's topic to close", func() bool { return utTopicOpen(bridge) == nil })
	waitUntil(t, "the unplugged camera's subscription to end", func() bool { return driver.rawSubscriptions() == 0 })
	driver.plug(utListing())
	waitUntil(t, "the camera's topic to return", func() bool { return utTopicOpen(bridge) != nil })

	stop()
	if utTopicOpen(bridge) != nil || driver.rawSubscriptions() != 0 {
		t.Fatalf("stopped with the topic open or the camera subscribed (%d)", driver.rawSubscriptions())
	}
}

// With nothing left to read its topic the camera is left idle, after a grace
// that keeps a reader that comes straight back from waiting on its start.
func TestUSBThermalCameraIsLeftIdleWhenNothingReadsItsTemperatures(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	bridge, _ := utSensors(t, driver)
	waitUntil(t, "the camera's temperatures to be a topic", func() bool { return utTopicOpen(bridge) != nil })
	remove := bridge.Tap(func(ros2sensor.Message) {})
	waitUntil(t, "a reader to start the camera", func() bool { return driver.rawSubscriptions() == 1 })

	remove()
	remove = bridge.Tap(func(ros2sensor.Message) {})
	time.Sleep(3 * usbThermalIdleGrace)
	if driver.rawSubscriptions() != 1 {
		t.Fatal("a reader that came straight back found the camera stopped")
	}
	remove()
	waitUntil(t, "the camera to be left idle", func() bool { return driver.rawSubscriptions() == 0 })
}

// A campaign names the camera's temperatures as it names a paired sensor,
// and its episode opens with what the camera measured before the trigger.
func TestCampaignRecordsUSBThermalTemperaturesWithPreRoll(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	driver := newFakeUSBThermal(utListing())
	bridge, _ := utSensors(t, driver)
	service.SetSensorBridge(bridge)
	waitUntil(t, "the camera's temperatures to be a topic", func() bool { return utTopicOpen(bridge) != nil })

	source, listed := sourceByID(newSensorROS2DataAdapter(bridge).Discover(context.Background()), utTopicSource)
	if !listed || source.Kind != "ros2" || source.Name != utTopic || source.Detail != "sensor_msgs/msg/Image" {
		t.Fatalf("source = %+v, listed %v", source, listed)
	}
	mustDeploy(t, service, `version: 1
name: hot-spot
sources:
  - ros2: `+utTopic+`
capture:
  buffer: 2s
  drain: 0s
  after_trigger: 30ms
  triggers:
    - event: too_hot
upload: {when: wifi, destination: example-episodes}
export: {annotation: cvat}
`)
	adapter := sensorAdapterOf(t, service)
	waitUntil(t, "the sensor pre-roll is armed", func() bool { return adapter.armedFor("hot-spot") != nil })
	// The armed campaign is what reads the topic, so it is what runs the camera.
	waitUntil(t, "the armed campaign to start the camera", func() bool { return driver.rawSubscriptions() == 1 })
	for i := 0; i < 3; i++ {
		driver.raw <- utRawFrame(uint16(100+i), time.Now(), utCounts(24.5), nil)
		time.Sleep(20 * time.Millisecond)
	}
	episode, err := service.CampaignTrigger(context.Background(), &agentpbv2.DataCampaignTriggerRequest{Name: "hot-spot", Reason: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	manifest, _, err := manager.Inspect(episode.GetId(), false)
	for (errors.Is(err, os.ErrNotExist) || manager.Status() != nil) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		manifest, _, err = manager.Inspect(episode.GetId(), false)
	}
	if err != nil {
		t.Fatal(err)
	}
	var recorded *data.SourceStats
	for i := range manifest.Sources {
		if manifest.Sources[i].Source.ID == utTopicSource {
			recorded = &manifest.Sources[i]
		}
	}
	if recorded == nil {
		t.Fatalf("the manifest has no %s: %+v", utTopicSource, manifest.Sources)
	}
	if recorded.RequestedOffset != -(2*time.Second).Nanoseconds() || recorded.Count != 3 {
		t.Fatalf("requested offset %d, count %d", recorded.RequestedOffset, recorded.Count)
	}
	if reach := time.Duration(-recorded.ActualOffset); reach < 60*time.Millisecond || reach > 2*time.Second {
		t.Fatalf("actual offset = %d: the recording reaches %s before the trigger", recorded.ActualOffset, reach)
	}
	if !strings.Contains(recorded.Source.Detail, "sensor pre-roll: requested 2s buffer, flushed 3 message(s) reaching ") {
		t.Fatalf("detail = %q", recorded.Source.Detail)
	}
	waitUntil(t, "the sensor pre-roll is armed again", func() bool { return adapter.armedFor("hot-spot") != nil })
	adapter.Disarm("hot-spot")
}

// A picture of the camera's temperatures is drawn by the scale and size its
// topic states, as for any grid: two pixels a value, at 256 values a row.
func TestUSBThermalTemperaturesRenderAsAPictureOfTheirGrid(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	bridge, _ := utSensors(t, driver)
	waitUntil(t, "the camera's temperatures to be a topic", func() bool { return utTopicOpen(bridge) != nil })
	grid := utTopicOpen(bridge).Grid
	values := make([]byte, grid.Bytes())
	if !usbThermalGrid(utRawFrame(1, time.Now(), utCounts(24.5), map[[2]int]uint16{{10, 10}: utCounts(80), {20, 20}: 0}), grid, values) {
		t.Fatal("a frame of the camera is not one grid of its topic")
	}
	picture, err := renderSensorGrid(grid, values)
	if err != nil {
		t.Fatal(err)
	}
	if size := picture.Bounds().Size(); size.X != 512 || size.Y != 384 {
		t.Fatalf("picture is %v, want 512x384", size)
	}
	if got := picture.RGBAAt(20, 20); got != thermalPaletteHotEnd {
		t.Fatalf("the hottest pixel is drawn %v, want the palette's hot end", got)
	}
	if got := picture.RGBAAt(100, 100); got != thermalPaletteColdEnd {
		t.Fatalf("the room is drawn %v, want the palette's cold end: a pixel with no reading must not be the coldest", got)
	}
	if usbThermalGrid(utRawFrame(1, time.Now(), utCounts(24.5), nil), &ros2sensor.Grid{Width: 32, Height: 24, PerDegreeCelsius: 50}, values) {
		t.Fatal("a frame was written into a grid of another size")
	}
}
