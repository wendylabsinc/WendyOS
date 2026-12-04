package services

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/foxglove/mcap/go/mcap"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
)

const (
	testTemperatureTopic    = "/sensorlink/porch/temperature"
	testTemperatureSourceID = "ros2:sensorlink:domain-0:/sensorlink/porch/temperature"
	testPreRollCampaign     = "porch-alert"
)

// countingBridge stands in for the sensor bridge: a test places each message
// where it wants it in time, and counts the taps held.
type countingBridge struct {
	mu     sync.Mutex
	topics []ros2sensor.Topic
	taps   map[int]func(ros2sensor.Message)
	next   int
}

func newCountingBridge() *countingBridge {
	return &countingBridge{taps: map[int]func(ros2sensor.Message){}, topics: []ros2sensor.Topic{
		{Name: testTemperatureTopic, Type: "sensor_msgs/msg/Temperature"},
		{Name: testThermalTopic, Type: "sensor_msgs/msg/Image", Grid: &ros2sensor.Grid{Width: 32, Height: 24, PerDegreeCelsius: 50}},
	}}
}

func (b *countingBridge) Topics() []ros2sensor.Topic { return b.topics }

func (b *countingBridge) Tap(fn func(ros2sensor.Message)) (remove func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := b.next
	b.taps[id] = fn
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.taps, id)
	}
}

func (b *countingBridge) tapCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.taps)
}

// frame hands the taps one frame of a topic as the bridge does: its timing
// message, then its reading. number is the payload of both.
func (b *countingBridge) frame(topic string, number uint32, arrival, taken time.Time) {
	b.mu.Lock()
	taps := make([]func(ros2sensor.Message), 0, len(b.taps))
	for _, fn := range b.taps {
		taps = append(taps, fn)
	}
	rosType := ""
	for _, open := range b.topics {
		if open.Name == topic {
			rosType = open.Type
		}
	}
	b.mu.Unlock()
	payload := binary.LittleEndian.AppendUint32(nil, number)
	for _, fn := range taps {
		fn(ros2sensor.Message{Topic: ros2sensor.TimingTopic(topic), Type: ros2sensor.TimingType, Data: payload, Taken: taken, Arrival: arrival})
		fn(ros2sensor.Message{Topic: topic, Type: rosType, Data: payload, Taken: taken, Arrival: arrival})
	}
}

// steppedClock is a device clock a test sets: its wall clock and its boot
// clock differ by one constant.
type steppedClock struct {
	mu   sync.Mutex
	wall time.Time
}

const steppedClockBootedAtUnix = 1_799_990_000

func (c *steppedClock) set(wall time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = wall
}

func (c *steppedClock) boot(wall time.Time) int64 {
	return wall.UnixNano() - steppedClockBootedAtUnix*int64(time.Second)
}

func (c *steppedClock) sample() (data.ClockSample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	boot := c.boot(c.wall)
	return data.ClockSample{BootBeforeNanos: boot, TargetNanos: c.wall.UnixNano(), BootAfterNanos: boot}, nil
}

// preRollFixture is a sensor recorder on a clock the test sets, with a
// trigger a minute after the clock's start.
type preRollFixture struct {
	adapter *sensorROS2DataAdapter
	bridge  *countingBridge
	clock   *steppedClock
	trigger time.Time
	thermal data.Source
	number  uint32
}

func newPreRollFixture(t *testing.T) *preRollFixture {
	t.Helper()
	f := &preRollFixture{bridge: newCountingBridge(), clock: &steppedClock{}}
	f.trigger = time.Unix(steppedClockBootedAtUnix+10_000, 0)
	f.clock.set(f.trigger.Add(-time.Minute))
	f.adapter = newSensorROS2DataAdapter(f.bridge).(*sensorROS2DataAdapter)
	f.adapter.clock = f.clock.sample
	f.thermal, _ = sourceByID(f.adapter.Discover(context.Background()), testThermalSourceID)
	return f
}

// reading delivers one thermal frame that arrives at the trigger plus after
// and was taken 20 ms before it arrived. It returns the frame's number.
func (f *preRollFixture) reading(after time.Duration) uint32 {
	arrival := f.trigger.Add(after)
	f.clock.set(arrival)
	f.number++
	f.bridge.frame(testThermalTopic, f.number, arrival, arrival.Add(-20*time.Millisecond))
	return f.number
}

// session is an episode of campaign triggered at the fixture's trigger.
func (f *preRollFixture) session(t *testing.T, campaign string) data.CaptureSession {
	t.Helper()
	return data.CaptureSession{ID: "episode-test", Directory: t.TempDir(), RequestBootNanos: f.clock.boot(f.trigger), CampaignKey: campaign}
}

// start triggers campaign at the fixture's trigger; the recorder starts delay
// later.
func (f *preRollFixture) start(t *testing.T, campaign string, delay time.Duration, sources ...data.Source) (runningDataCapture, string) {
	t.Helper()
	return f.startSession(t, f.session(t, campaign), delay, sources...)
}

func (f *preRollFixture) startSession(t *testing.T, session data.CaptureSession, delay time.Duration, sources ...data.Source) (runningDataCapture, string) {
	t.Helper()
	f.clock.set(f.trigger.Add(delay))
	capture, err := f.adapter.Start(context.Background(), session, sources)
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	return capture, session.Directory
}

type recordedSensorMessage struct {
	topic        string
	number       uint32
	log, publish int64
}

// readSensorBag lists an episode's bridge recording in the order its messages
// were written.
func readSensorBag(t *testing.T, episode string) []recordedSensorMessage {
	t.Helper()
	key := safeCaptureName(sensorBridgeDomainID)
	f, err := os.Open(filepath.Join(episode, "ros2", key, key+"_0.mcap"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := mcap.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	it, err := reader.Messages(mcap.UsingIndex(false))
	if err != nil {
		t.Fatal(err)
	}
	var out []recordedSensorMessage
	for {
		_, channel, message, err := it.NextInto(nil)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, recordedSensorMessage{channel.Topic, binary.LittleEndian.Uint32(message.Data), int64(message.LogTime), int64(message.PublishTime)})
	}
}

func numbersOn(messages []recordedSensorMessage, topic string) []uint32 {
	var numbers []uint32
	for _, m := range messages {
		if m.topic == topic {
			numbers = append(numbers, m.number)
		}
	}
	return numbers
}

func sameNumbers(got []uint32, want ...uint32) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func stopSensorCapture(t *testing.T, capture runningDataCapture, id string) data.CaptureResult {
	t.Helper()
	results, err := capture.Stop(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.SourceID == id {
			return result
		}
	}
	t.Fatalf("no result for %s in %+v", id, results)
	return data.CaptureResult{}
}

func sensorMessageAt(topic string, arrival time.Time, bytes int) ros2sensor.Message {
	return ros2sensor.Message{Topic: topic, Type: "sensor_msgs/msg/Image", Data: make([]byte, bytes), Taken: arrival, Arrival: arrival}
}

func TestSensorPreRollRingKeepsNoMoreThanItsBuffer(t *testing.T) {
	ring := sensorPreRollRing{buffer: 3 * time.Second, limitBytes: 1 << 20}
	start := time.Unix(1_800_000_000, 0)
	for i := 0; i <= 100; i++ {
		m := sensorMessageAt(testThermalTopic, start.Add(time.Duration(i)*100*time.Millisecond), 64)
		m.Grid, m.Values = &ros2sensor.Grid{Width: 1, Height: 1}, []byte{1, 2}
		ring.add(m)
	}
	if len(ring.messages) != 31 {
		t.Fatalf("the ring holds %d messages, want the 31 that arrived in its last 3 s", len(ring.messages))
	}
	if oldest, newest := ring.messages[0].Arrival, ring.messages[30].Arrival; newest.Sub(oldest) != 3*time.Second {
		t.Fatalf("the ring spans %s", newest.Sub(oldest))
	}
	if ring.bytes != 31*sensorPreRollEntryBytes(ring.messages[0]) {
		t.Fatalf("the ring counts %d bytes for 31 messages of %d", ring.bytes, sensorPreRollEntryBytes(ring.messages[0]))
	}
	if ring.cappedAt != 0 {
		t.Fatal("messages that aged out of the buffer were counted as lost to the byte cap")
	}
	if ring.messages[0].Values != nil || ring.messages[0].Grid != nil {
		t.Fatal("the ring kept a reading's values, which are the transport's to reuse")
	}
}

func TestSensorPreRollRingKeepsNoMoreThanItsByteCap(t *testing.T) {
	entry := sensorPreRollEntryBytes(sensorMessageAt(testThermalTopic, time.Time{}, 1000))
	ring := sensorPreRollRing{buffer: time.Hour, limitBytes: 10 * entry}
	start := time.Unix(1_800_000_000, 0)
	for i := 0; i < 25; i++ {
		ring.add(sensorMessageAt(testThermalTopic, start.Add(time.Duration(i)*time.Second), 1000))
		if ring.bytes > ring.limitBytes {
			t.Fatalf("after %d messages the ring holds %d bytes, over its cap of %d", i+1, ring.bytes, ring.limitBytes)
		}
	}
	if len(ring.messages) != 10 || !ring.messages[0].Arrival.Equal(start.Add(15*time.Second)) {
		t.Fatalf("the ring holds %d messages from %s, want the newest 10", len(ring.messages), ring.messages[0].Arrival.Sub(start))
	}
	if want := start.Add(14 * time.Second).UnixNano(); ring.cappedAt != want {
		t.Fatalf("the cap is said to have cut the ring at %d, want the arrival of the last message it cost (%d)", ring.cappedAt, want)
	}
	ring.add(sensorMessageAt(testThermalTopic, start.Add(30*time.Second), 20*entry))
	if len(ring.messages) != 0 || ring.bytes != 0 {
		t.Fatalf("a message larger than the cap left %d messages and %d bytes in the ring", len(ring.messages), ring.bytes)
	}
}

// The point of arming: the episode holds what the sensor read in the buffer
// before the trigger, with the times those readings arrived and were taken,
// then what it reads from the trigger on.
func TestSensorPreRollOpensTheEpisodeBeforeTheTrigger(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	for at := -5 * time.Second; at < 0; at += 500 * time.Millisecond {
		f.reading(at)
	}
	capture, episode := f.start(t, testPreRollCampaign, 30*time.Millisecond, f.thermal)
	f.reading(100 * time.Millisecond)
	f.reading(600 * time.Millisecond)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	// Readings 1 to 4 arrived more than 3 s before the trigger.
	messages := readSensorBag(t, episode)
	if got := numbersOn(messages, testThermalTopic); !sameNumbers(got, 5, 6, 7, 8, 9, 10, 11, 12) {
		t.Fatalf("recorded readings %v, want 5 to 10 from the buffer and then 11 and 12", got)
	}
	if got := numbersOn(messages, ros2sensor.TimingTopic(testThermalTopic)); !sameNumbers(got, 5, 6, 7, 8, 9, 10, 11, 12) {
		t.Fatalf("recorded timing of frames %v, want that of every recorded reading", got)
	}
	for i, m := range messages {
		after := -3*time.Second + time.Duration(m.number-5)*500*time.Millisecond
		if m.number > 10 {
			after = 100*time.Millisecond + time.Duration(m.number-11)*500*time.Millisecond
		}
		arrival := f.trigger.Add(after)
		if m.log != arrival.UnixNano() || m.publish != arrival.Add(-20*time.Millisecond).UnixNano() {
			t.Fatalf("frame %d on %s is logged at %d and published at %d, want its arrival %d and 20 ms before it", m.number, m.topic, m.log, m.publish, arrival.UnixNano())
		}
		if i > 0 && m.log < messages[i-1].log {
			t.Fatalf("message %d is logged before the one written ahead of it", i)
		}
		if i%2 == 0 && m.topic != ros2sensor.TimingTopic(testThermalTopic) {
			t.Fatalf("message %d is on %s, want each frame's timing ahead of its reading", i, m.topic)
		}
	}

	if result.Count != 8 {
		t.Fatalf("count = %d, want the 8 readings recorded", result.Count)
	}
	if want := -(3*time.Second + 20*time.Millisecond).Nanoseconds(); result.ActualOffset == nil || *result.ActualOffset != want {
		t.Fatalf("actual offset = %v, want %d: the earliest reading was taken 3.02 s before the trigger", result.ActualOffset, want)
	}
	if want := "sensor_msgs/msg/Image (sensor pre-roll: requested 3s buffer, flushed 6 message(s) reaching 3.02s before the trigger)"; result.SourceDetail != want {
		t.Fatalf("detail = %q\n  want %q", result.SourceDetail, want)
	}
	if f.bridge.tapCount() != 0 {
		t.Fatalf("%d taps are held after the episode", f.bridge.tapCount())
	}
}

// Readings keep arriving while the buffer is written into the episode. Each
// is recorded once, in the order it arrived, whichever side of the hand-over
// it fell on.
func TestSensorPreRollSeamNeitherRepeatsNorLosesAMessage(t *testing.T) {
	bridge := newCountingBridge()
	adapter := newSensorROS2DataAdapter(bridge).(*sensorROS2DataAdapter)
	sources := adapter.Discover(context.Background())
	adapter.Arm(testPreRollCampaign, time.Minute, sources)

	stop := make(chan struct{})
	sent := map[string]uint32{}
	var senders sync.WaitGroup
	for _, topic := range []string{testThermalTopic, testTemperatureTopic} {
		senders.Add(1)
		go func() {
			defer senders.Done()
			var number uint32
			for {
				select {
				case <-stop:
					bridge.mu.Lock()
					sent[topic] = number
					bridge.mu.Unlock()
					return
				default:
				}
				number++
				now := time.Now()
				bridge.frame(topic, number, now, now)
				time.Sleep(50 * time.Microsecond)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	_, trigger, _, err := data.CaptureReceipt()
	if err != nil {
		t.Fatal(err)
	}
	episode := t.TempDir()
	capture, err := adapter.Start(context.Background(), data.CaptureSession{ID: "episode-test", Directory: episode, RequestBootNanos: trigger, CampaignKey: testPreRollCampaign}, sources)
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	time.Sleep(20 * time.Millisecond)
	close(stop)
	senders.Wait()
	if _, err := capture.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	messages := readSensorBag(t, episode)
	for _, topic := range []string{testThermalTopic, testTemperatureTopic} {
		if sent[topic] < 20 {
			t.Fatalf("only %d frames were sent on %s", sent[topic], topic)
		}
		for _, recorded := range []string{topic, ros2sensor.TimingTopic(topic)} {
			numbers := numbersOn(messages, recorded)
			if uint32(len(numbers)) != sent[topic] {
				t.Fatalf("%s: %d messages recorded of %d sent", recorded, len(numbers), sent[topic])
			}
			for i, number := range numbers {
				if number != uint32(i+1) {
					t.Fatalf("%s: message %d of the recording is number %d", recorded, i+1, number)
				}
			}
		}
	}
}

func TestSensorPreRollSaysWhenTheCampaignWasArmedLessThanTheBufferAgo(t *testing.T) {
	f := newPreRollFixture(t)
	f.clock.set(f.trigger.Add(-time.Second))
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	f.reading(-800 * time.Millisecond)
	capture, _ := f.start(t, testPreRollCampaign, 0, f.thermal)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	if want := -(820 * time.Millisecond).Nanoseconds(); result.ActualOffset == nil || *result.ActualOffset != want {
		t.Fatalf("actual offset = %v, want %d", result.ActualOffset, want)
	}
	if want := "(sensor pre-roll: requested 3s buffer, flushed 1 message(s) reaching 820ms before the trigger; armed less than the buffer before the trigger, so achieved pre-roll is shorter than requested)"; !strings.HasSuffix(result.SourceDetail, want) {
		t.Fatalf("detail = %q\n  want it to end %q", result.SourceDetail, want)
	}
}

func TestSensorPreRollSaysWhenTheByteCapCutItShort(t *testing.T) {
	f := newPreRollFixture(t)
	// Room for two frames: a frame is its timing message and its reading.
	f.adapter.preRollLimitBytes = 4 * sensorPreRollEntryBytes(ros2sensor.Message{Data: make([]byte, 4)})
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	for at := -2500 * time.Millisecond; at < 0; at += 500 * time.Millisecond {
		f.reading(at)
	}
	capture, episode := f.start(t, testPreRollCampaign, 0, f.thermal)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	if got := numbersOn(readSensorBag(t, episode), testThermalTopic); !sameNumbers(got, 4, 5) {
		t.Fatalf("recorded readings %v, want the two the cap left room for", got)
	}
	if want := -(1020 * time.Millisecond).Nanoseconds(); result.ActualOffset == nil || *result.ActualOffset != want {
		t.Fatalf("actual offset = %v, want %d", result.ActualOffset, want)
	}
	if !strings.Contains(result.SourceDetail, "flushed 2 message(s) reaching 1.02s before the trigger; the 0 MiB pre-roll ring cap bounded the retained window below the requested buffer, so achieved pre-roll is shorter than requested") {
		t.Fatalf("detail = %q, want it to say the cap cut the pre-roll short", result.SourceDetail)
	}
	if strings.Contains(result.SourceDetail, "armed less") {
		t.Fatalf("detail = %q: the campaign was armed a minute before the trigger", result.SourceDetail)
	}
}

func TestSensorPreRollSaysWhenNothingWasBuffered(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	f.reading(-10 * time.Second)
	capture, episode := f.start(t, testPreRollCampaign, 0, f.thermal)
	f.reading(100 * time.Millisecond)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	if got := numbersOn(readSensorBag(t, episode), testThermalTopic); !sameNumbers(got, 2) {
		t.Fatalf("recorded readings %v, want only the one after the trigger", got)
	}
	if want := (80 * time.Millisecond).Nanoseconds(); result.ActualOffset == nil || *result.ActualOffset != want {
		t.Fatalf("actual offset = %v, want %d: the first reading was taken 80 ms after the trigger", result.ActualOffset, want)
	}
	if want := "(sensor pre-roll: requested 3s buffer, but no reading was buffered before the trigger; the recording opens at the trigger)"; !strings.HasSuffix(result.SourceDetail, want) {
		t.Fatalf("detail = %q\n  want it to end %q", result.SourceDetail, want)
	}
}

func TestSensorPreRollDisarmReleasesTheTapAndTheRing(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	if f.bridge.tapCount() != 1 {
		t.Fatalf("an armed campaign holds %d taps, want 1", f.bridge.tapCount())
	}
	f.reading(-2 * time.Second)
	armed := f.adapter.armedFor(testPreRollCampaign)
	if armed == nil || len(armed.ring.messages) != 2 {
		t.Fatalf("the armed ring = %+v, want one frame's two messages", armed)
	}
	// Armed again, a campaign has one ring and one tap, not two.
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	if f.bridge.tapCount() != 1 {
		t.Fatalf("a campaign armed twice holds %d taps, want 1", f.bridge.tapCount())
	}
	f.reading(-1500 * time.Millisecond)

	f.adapter.Disarm(testPreRollCampaign)
	if f.bridge.tapCount() != 0 {
		t.Fatalf("%d taps are held after disarming", f.bridge.tapCount())
	}
	if f.adapter.armedFor(testPreRollCampaign) != nil {
		t.Fatal("the campaign is still armed after disarming")
	}
	armed.mu.Lock()
	kept := len(armed.ring.messages)
	armed.mu.Unlock()
	if kept != 0 {
		t.Fatalf("a disarmed ring still holds %d messages", kept)
	}
	f.adapter.Disarm(testPreRollCampaign)

	// A trigger that still arrives records from the trigger on, and says
	// nothing of a pre-roll nobody kept.
	capture, episode := f.start(t, testPreRollCampaign, 0, f.thermal)
	if f.bridge.tapCount() != 1 {
		t.Fatalf("a recording holds %d taps, want its own", f.bridge.tapCount())
	}
	last := f.reading(100 * time.Millisecond)
	result := stopSensorCapture(t, capture, testThermalSourceID)
	if got := numbersOn(readSensorBag(t, episode), testThermalTopic); !sameNumbers(got, last) {
		t.Fatalf("recorded readings %v, want only %d", got, last)
	}
	if strings.Contains(result.SourceDetail, "pre-roll") {
		t.Fatalf("detail = %q", result.SourceDetail)
	}
	if f.bridge.tapCount() != 0 {
		t.Fatalf("%d taps are held after the episode", f.bridge.tapCount())
	}
}

// A ring whose campaign triggers without its sensor among the episode's
// sources is released, not left tapping.
func TestSensorPreRollIsReleasedWhenTheEpisodeRecordsNoSensor(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	capture, err := f.adapter.Start(context.Background(), data.CaptureSession{ID: "e", Directory: t.TempDir(), CampaignKey: testPreRollCampaign}, []data.Source{{ID: "v4l2:/dev/video0", Kind: "camera"}})
	if err != nil || capture != nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	if f.bridge.tapCount() != 0 || f.adapter.armedFor(testPreRollCampaign) != nil {
		t.Fatalf("%d taps are held for a campaign whose episode records no sensor", f.bridge.tapCount())
	}
}

// Two campaigns that name one topic each keep their own buffer of it, with
// one tap each, and one's episode takes nothing from the other's.
func TestSensorPreRollTwoArmedCampaignsEachKeepTheirOwn(t *testing.T) {
	f := newPreRollFixture(t)
	temperature, _ := sourceByID(f.adapter.Discover(context.Background()), testTemperatureSourceID)
	f.adapter.Arm("long", 3*time.Second, []data.Source{f.thermal, temperature})
	f.adapter.Arm("short", time.Second, []data.Source{f.thermal})
	if f.bridge.tapCount() != 2 {
		t.Fatalf("two armed campaigns hold %d taps, want one each whatever the number of their topics", f.bridge.tapCount())
	}
	for at := -4 * time.Second; at < 0; at += 500 * time.Millisecond {
		f.reading(at)
	}

	long, longEpisode := f.start(t, "long", 0, f.thermal, temperature)
	if f.bridge.tapCount() != 2 || f.adapter.armedFor("short") == nil {
		t.Fatalf("after one campaign triggered, %d taps are held, want its recording's and the other campaign's", f.bridge.tapCount())
	}
	short, shortEpisode := f.start(t, "short", 0, f.thermal)
	live := f.reading(100 * time.Millisecond)
	longResult := stopSensorCapture(t, long, testThermalSourceID)
	shortResult := stopSensorCapture(t, short, testThermalSourceID)

	if got := numbersOn(readSensorBag(t, longEpisode), testThermalTopic); !sameNumbers(got, 3, 4, 5, 6, 7, 8, live) {
		t.Fatalf("the 3 s campaign recorded readings %v", got)
	}
	if got := numbersOn(readSensorBag(t, shortEpisode), testThermalTopic); !sameNumbers(got, 7, 8, live) {
		t.Fatalf("the 1 s campaign recorded readings %v", got)
	}
	if !strings.Contains(longResult.SourceDetail, "requested 3s buffer, flushed 6 message(s) reaching 3.02s") || !strings.Contains(shortResult.SourceDetail, "requested 1s buffer, flushed 2 message(s) reaching 1.02s") {
		t.Fatalf("details = %q and %q", longResult.SourceDetail, shortResult.SourceDetail)
	}
	if f.bridge.tapCount() != 0 {
		t.Fatalf("%d taps are held after both episodes", f.bridge.tapCount())
	}
}

func ringState(armed *armedSensorCampaign) (messages, bytes int, held bool) {
	armed.mu.Lock()
	defer armed.mu.Unlock()
	return len(armed.ring.messages), armed.ring.bytes, armed.ring.held
}

// The sensor recorder starts after the recorders ahead of it, and a camera can
// take seconds. Told of the trigger before any of them starts, the ring keeps
// the buffer before the trigger, not the buffer before it is written out.
func TestSensorPreRollHeldFromTheTriggerOutlastsALateStart(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	armed := f.adapter.armedFor(testPreRollCampaign)
	for at := -5 * time.Second; at < 0; at += 500 * time.Millisecond {
		f.reading(at)
		armed.sampleClock()
	}
	session := f.session(t, testPreRollCampaign)
	f.clock.set(f.trigger.Add(time.Millisecond))
	f.adapter.HoldPreRoll(session)
	// Four seconds pass before this recorder's turn, more than the buffer.
	for at := 500 * time.Millisecond; at <= 4*time.Second; at += 500 * time.Millisecond {
		f.reading(at)
		armed.sampleClock()
	}
	capture, episode := f.startSession(t, session, 4100*time.Millisecond, f.thermal)
	f.reading(4500 * time.Millisecond)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	messages := readSensorBag(t, episode)
	if got := numbersOn(messages, testThermalTopic); !sameNumbers(got, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19) {
		t.Fatalf("recorded readings %v, want 5 to 10 from the 3 s before the trigger and every one since", got)
	}
	for i, m := range messages {
		if i > 0 && m.log < messages[i-1].log {
			t.Fatalf("message %d is logged before the one written ahead of it", i)
		}
	}
	if want := -(3*time.Second + 20*time.Millisecond).Nanoseconds(); result.ActualOffset == nil || *result.ActualOffset != want {
		t.Fatalf("actual offset = %v, want %d", result.ActualOffset, want)
	}
	if want := "(sensor pre-roll: requested 3s buffer, flushed 6 message(s) reaching 3.02s before the trigger)"; !strings.HasSuffix(result.SourceDetail, want) {
		t.Fatalf("detail = %q\n  want it to end %q", result.SourceDetail, want)
	}
	// The clock samples kept reach back as far as the readings do.
	raw, err := os.ReadFile(filepath.Join(episode, "ros2", safeCaptureName(sensorBridgeDomainID)+"-clock_samples.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if first := strings.SplitN(string(raw), "\n", 2)[0]; !strings.Contains(first, `"episode_nanos":-4000000000,`) {
		t.Fatalf("the clock samples open with %s, want the one a second before the buffer", first)
	}
}

// A ring held for a trigger is still bounded by the byte cap, and the episode
// says so when the cap cost it the buffer.
func TestSensorPreRollHeldRingKeepsToItsByteCap(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.preRollLimitBytes = 4 * sensorPreRollEntryBytes(ros2sensor.Message{Data: make([]byte, 4)})
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	armed := f.adapter.armedFor(testPreRollCampaign)
	f.reading(-time.Second)
	f.reading(-500 * time.Millisecond)
	session := f.session(t, testPreRollCampaign)
	f.adapter.HoldPreRoll(session)
	for at := 500 * time.Millisecond; at <= 1500*time.Millisecond; at += 500 * time.Millisecond {
		f.reading(at)
		if _, bytes, _ := ringState(armed); bytes > f.adapter.preRollLimitBytes {
			t.Fatalf("the held ring holds %d bytes, over its cap of %d", bytes, f.adapter.preRollLimitBytes)
		}
	}
	capture, episode := f.startSession(t, session, 2*time.Second, f.thermal)
	result := stopSensorCapture(t, capture, testThermalSourceID)
	if got := numbersOn(readSensorBag(t, episode), testThermalTopic); !sameNumbers(got, 4, 5) {
		t.Fatalf("recorded readings %v, want the two the cap left room for", got)
	}
	if want := "but no reading was buffered before the trigger; the recording opens at the trigger; the 0 MiB pre-roll ring cap bounded the retained window below the requested buffer, so achieved pre-roll is shorter than requested)"; !strings.HasSuffix(result.SourceDetail, want) {
		t.Fatalf("detail = %q\n  want it to end %q", result.SourceDetail, want)
	}
}

// An episode that does not start after all, or a campaign disarmed meanwhile,
// leaves no ring held: it goes back to keeping its buffer, or goes.
func TestSensorPreRollHoldIsLetGoWhenTheEpisodeDoesNotStart(t *testing.T) {
	f := newPreRollFixture(t)
	f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{f.thermal})
	armed := f.adapter.armedFor(testPreRollCampaign)
	f.reading(-2 * time.Second)
	f.reading(-time.Second)
	f.adapter.HoldPreRoll(f.session(t, testPreRollCampaign))
	f.reading(5 * time.Second)
	if messages, _, held := ringState(armed); messages != 6 || !held {
		t.Fatalf("the held ring holds %d messages (held: %v), want the three frames since the buffer opened", messages, held)
	}
	f.adapter.ReleasePreRoll(testPreRollCampaign)
	if messages, _, held := ringState(armed); messages != 2 || held {
		t.Fatalf("let go, the ring holds %d messages (held: %v), want the frame of its last 3 s", messages, held)
	}
	if f.adapter.armedFor(testPreRollCampaign) != armed || f.bridge.tapCount() != 1 {
		t.Fatal("letting go of the hold disarmed the campaign")
	}

	f.adapter.HoldPreRoll(f.session(t, testPreRollCampaign))
	f.adapter.Disarm(testPreRollCampaign)
	if kept, _, _ := ringState(armed); kept != 0 || f.bridge.tapCount() != 0 || f.adapter.armedFor(testPreRollCampaign) != nil {
		t.Fatalf("disarmed while held, the campaign keeps %d taps and a ring", f.bridge.tapCount())
	}
	// Nothing armed: nothing to hold or let go.
	f.adapter.HoldPreRoll(f.session(t, testPreRollCampaign))
	f.adapter.ReleasePreRoll(testPreRollCampaign)
}

// A reader places a message on the episode's timeline through the clock
// sample nearest to it, and the viewer refuses one more than two seconds from
// any sample. So the samples taken while armed open the file.
func TestSensorPreRollMessagesAreWithinReachOfAClockSample(t *testing.T) {
	f := newPreRollFixture(t)
	f.clock.set(f.trigger.Add(-10 * time.Second))
	f.adapter.Arm(testPreRollCampaign, 5*time.Second, []data.Source{f.thermal})
	armed := f.adapter.armedFor(testPreRollCampaign)
	for at := -9 * time.Second; at < 0; at += time.Second {
		f.reading(at)
		armed.sampleClock()
	}
	capture, episode := f.start(t, testPreRollCampaign, 10*time.Millisecond, f.thermal)
	result := stopSensorCapture(t, capture, testThermalSourceID)

	raw, err := os.Open(filepath.Join(episode, "ros2", safeCaptureName(sensorBridgeDomainID)+"-clock_samples.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	type row struct {
		Kind         string           `json:"kind"`
		EpisodeNanos int64            `json:"episode_nanos"`
		Sample       data.ClockSample `json:"sample"`
	}
	var rows []row
	for lines := bufio.NewScanner(raw); lines.Scan(); {
		var r row
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil || r.Kind != "host_realtime_sandwich" {
			t.Fatalf("clock sample %q: %v", lines.Text(), err)
		}
		if len(rows) > 0 && r.EpisodeNanos <= rows[len(rows)-1].EpisodeNanos {
			t.Fatalf("clock sample at %d follows one at %d: a reader takes that for a clock that jumped", r.EpisodeNanos, rows[len(rows)-1].EpisodeNanos)
		}
		rows = append(rows, r)
	}
	if len(rows) < 6 {
		t.Fatalf("%d clock samples, want one for each second of the buffer and the recording's own", len(rows))
	}
	if first := time.Duration(rows[0].EpisodeNanos); first > -5*time.Second || first < -6*time.Second {
		t.Fatalf("the first clock sample is at %s, want the one that opens the 5 s buffer", first)
	}
	if got := result.Mappings[0].Samples; got != uint64(len(rows)) {
		t.Fatalf("the mapping counts %d samples, the file has %d", got, len(rows))
	}
	messages := readSensorBag(t, episode)
	if got := numbersOn(messages, testThermalTopic); !sameNumbers(got, 5, 6, 7, 8, 9) {
		t.Fatalf("recorded readings %v, want the five of the last 5 s", got)
	}
	for _, m := range messages {
		nearest := rows[0]
		for _, r := range rows {
			if abs64(m.log-r.Sample.TargetNanos) < abs64(m.log-nearest.Sample.TargetNanos) {
				nearest = r
			}
		}
		if apart := time.Duration(abs64(m.log - nearest.Sample.TargetNanos)); apart > 2*time.Second {
			t.Fatalf("frame %d is %s from the nearest clock sample", m.number, apart)
		}
		if placed, want := nearest.EpisodeNanos+m.log-nearest.Sample.TargetNanos, m.log-f.trigger.UnixNano(); placed != want {
			t.Fatalf("frame %d is placed at %d ns of the episode, want %d", m.number, placed, want)
		}
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// The buffer holds readings, not pictures of them, so a source that asks for
// a picture is told its picture has no pre-roll.
func TestSensorPreRollSaysThatAPictureStartsAtTheTrigger(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	f := newPreRollFixture(t)
	f.adapter.pictures.video = func() *VideoService { return svc }
	f.adapter.pictures.monotonicMapping = steadyMonotonicMapping()
	for _, store := range []string{data.CaptureStoreBoth, data.CaptureStorePicture} {
		source := f.thermal
		source.Capture = &data.SourceCapture{Store: store}
		f.adapter.Arm(testPreRollCampaign, 3*time.Second, []data.Source{source})
		f.reading(-time.Second)
		capture, _ := f.start(t, testPreRollCampaign, 0, source)
		result := stopSensorCapture(t, capture, testThermalSourceID)
		if !strings.Contains(result.SourceDetail, "a picture has no pre-roll: it starts at the trigger") {
			t.Fatalf("store: %s: detail = %q, want it to say the picture has no pre-roll", store, result.SourceDetail)
		}
		if kept := strings.Contains(result.SourceDetail, "flushed 1 message(s)"); kept != (store == data.CaptureStoreBoth) {
			t.Fatalf("store: %s: detail = %q", store, result.SourceDetail)
		}
		if f.bridge.tapCount() != 0 {
			t.Fatalf("store: %s: %d taps are held after the episode", store, f.bridge.tapCount())
		}
	}

	// Without a campaign's buffer there is no pre-roll to speak of.
	source := f.thermal
	source.Capture = &data.SourceCapture{Store: data.CaptureStoreBoth}
	capture, _ := f.start(t, data.AdHocEpisodeKey, 0, source)
	if result := stopSensorCapture(t, capture, testThermalSourceID); strings.Contains(result.SourceDetail, "pre-roll") {
		t.Fatalf("detail = %q", result.SourceDetail)
	}
}
