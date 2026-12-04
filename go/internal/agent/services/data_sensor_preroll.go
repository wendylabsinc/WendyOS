package services

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
)

// Pre-roll for the sensor recorder. While a campaign with a buffer is armed,
// the messages of the bridge topics it names are kept in memory, the last
// `buffer` of them, so that its episode opens with what the sensors read
// before the trigger. The campaign's recording then goes on through the tap
// that filled the buffer, which is what keeps a message from being written
// twice or not at all where the two meet.

// sensorPreRollLimitBytes bounds what one armed campaign keeps, across all of
// its topics. A ring keeps the smaller of `buffer` and this many bytes, so a
// long buffer of a fast sensor cannot exhaust the device's memory; when the
// bytes run out first the episode says its pre-roll is shorter than asked.
// Sensor readings are small beside video (an armed camera may keep
// preRollCameraLimitBytes): this holds the longest buffer a campaign may ask,
// five minutes, of a 32x24 grid read sixteen times a second, and about half a
// minute of an inertial unit read a thousand times a second.
const sensorPreRollLimitBytes = 16 << 20

// sensorPictureHasNoPreRoll is said of a source whose picture is recorded for
// an armed campaign.
const sensorPictureHasNoPreRoll = "a picture has no pre-roll: it starts at the trigger"

// sensorPreRollEntryBytes is what keeping one message costs.
func sensorPreRollEntryBytes(m ros2sensor.Message) int {
	return len(m.Data) + int(unsafe.Sizeof(m))
}

// sensorPreRollRing holds the newest messages of a campaign's topics, in the
// order they came, bounded in time and in bytes. It is not synchronised.
type sensorPreRollRing struct {
	buffer     time.Duration
	limitBytes int
	messages   []ros2sensor.Message
	bytes      int
	// newest is the latest arrival seen, in nanoseconds since the epoch.
	newest int64
	// from, while held, is the earliest arrival still wanted: an episode has
	// been triggered, and nothing from its buffer on ages out until the ring
	// is written into it. Only the byte cap bounds a held ring.
	held bool
	from int64
	// cappedAt is the latest arrival the byte cap cost, zero when it cost none.
	cappedAt int64
}

func (r *sensorPreRollRing) add(m ros2sensor.Message) {
	// A reading's values are the transport's to reuse once the tap returns.
	m.Grid, m.Values = nil, nil
	r.messages = append(r.messages, m)
	r.bytes += sensorPreRollEntryBytes(m)
	r.newest = max(r.newest, m.Arrival.UnixNano())
	r.evict()
}

// cutoff is the earliest arrival the ring keeps.
func (r *sensorPreRollRing) cutoff() int64 {
	if r.held {
		return r.from
	}
	return r.newest - r.buffer.Nanoseconds()
}

func (r *sensorPreRollRing) evict() {
	cutoff := r.cutoff()
	for len(r.messages) > 0 {
		arrival := r.messages[0].Arrival.UnixNano()
		if arrival >= cutoff {
			if r.bytes <= r.limitBytes {
				return
			}
			r.cappedAt = max(r.cappedAt, arrival)
		}
		r.bytes -= sensorPreRollEntryBytes(r.messages[0])
		// Slicing alone leaves the payload reachable through the array.
		r.messages[0] = ros2sensor.Message{}
		r.messages = r.messages[1:]
	}
}

// hold fixes the start of what the ring keeps, for an episode whose window
// opens at from.
func (r *sensorPreRollRing) hold(from int64) {
	r.held, r.from = true, from
	r.evict()
}

// letGo ends a hold whose episode did not start: the ring keeps its buffer
// again.
func (r *sensorPreRollRing) letGo() {
	r.held = false
	r.evict()
}

// take empties the ring into its caller's hands.
func (r *sensorPreRollRing) take() []ros2sensor.Message {
	messages := r.messages
	r.messages, r.bytes = nil, 0
	return messages
}

// armedSensorCampaign is the pre-roll of one armed campaign: one tap on the
// bridge for all of its topics, the ring that tap fills, and the clock
// samples a reader needs to place the ring's messages on an episode's
// timeline.
type armedSensorCampaign struct {
	buffer  time.Duration
	armedAt int64
	clock   func() (data.ClockSample, error)
	remove  func()

	mu     sync.Mutex
	topics map[string]bool
	ring   sensorPreRollRing
	clocks []data.ClockSample
	// live is the recording the ring was written into; the tap feeds it from
	// then on.
	live     *sensorROS2Capture
	released bool

	stopSampling sync.Once
	samplerStop  chan struct{}
	samplerDone  chan struct{}
}

// Arm starts keeping, for a campaign with a buffer, the messages of the
// bridge topics among its sources. A topic need not be open yet: it is kept
// from its first message on.
func (a *sensorROS2DataAdapter) Arm(campaignKey string, buffer time.Duration, selected []data.Source) {
	if buffer <= 0 {
		return
	}
	topics := map[string]bool{}
	for _, source := range selected {
		if topic, ok := sensorBridgeTopic(source.ID); ok {
			topics[topic] = true
		}
	}
	if len(topics) == 0 {
		return
	}
	armed := &armedSensorCampaign{buffer: buffer, armedAt: time.Now().UnixNano(), clock: a.clock, topics: topics,
		ring:        sensorPreRollRing{buffer: buffer, limitBytes: a.preRollLimitBytes},
		samplerStop: make(chan struct{}), samplerDone: make(chan struct{})}
	if sample, err := a.clock(); err == nil {
		armed.armedAt = sample.TargetNanos
	}
	armed.sampleClock()
	armed.remove = a.bridge.Tap(armed.offer)
	go armed.keepSampling()

	a.armedMu.Lock()
	if a.armed == nil {
		a.armed = make(map[string]*armedSensorCampaign)
	}
	previous := a.armed[campaignKey]
	a.armed[campaignKey] = armed
	a.armedMu.Unlock()
	previous.release()
}

// Disarm stops keeping a campaign's pre-roll and lets go of what was kept.
func (a *sensorROS2DataAdapter) Disarm(campaignKey string) {
	a.takeArmed(campaignKey).release()
}

// HoldPreRoll is told of an episode's trigger before any recorder starts. The
// recorders start one after another and this one's turn may come seconds
// later, so from here the campaign's ring keeps everything back to the buffer
// before that trigger, however long the wait, until Start writes it out.
func (a *sensorROS2DataAdapter) HoldPreRoll(session data.CaptureSession) {
	armed := a.armedFor(session.CampaignKey)
	if armed == nil {
		return
	}
	trigger, _ := triggerWallNanos(a.clock, session.RequestBootNanos)
	armed.mu.Lock()
	defer armed.mu.Unlock()
	if !armed.released && armed.live == nil {
		armed.ring.hold(trigger - armed.buffer.Nanoseconds())
	}
}

// ReleasePreRoll is told that the episode HoldPreRoll announced did not
// start. A ring still waiting for it keeps its buffer again.
func (a *sensorROS2DataAdapter) ReleasePreRoll(campaignKey string) {
	armed := a.armedFor(campaignKey)
	if armed == nil {
		return
	}
	armed.mu.Lock()
	defer armed.mu.Unlock()
	armed.ring.letGo()
}

// takeArmed removes and returns a campaign's pre-roll, nil when it has none.
func (a *sensorROS2DataAdapter) takeArmed(campaignKey string) *armedSensorCampaign {
	a.armedMu.Lock()
	defer a.armedMu.Unlock()
	armed := a.armed[campaignKey]
	delete(a.armed, campaignKey)
	return armed
}

func (a *sensorROS2DataAdapter) armedFor(campaignKey string) *armedSensorCampaign {
	a.armedMu.Lock()
	defer a.armedMu.Unlock()
	return a.armed[campaignKey]
}

// offer is the campaign's tap on the bridge.
func (a *armedSensorCampaign) offer(m ros2sensor.Message) {
	a.mu.Lock()
	if live := a.live; live != nil {
		a.mu.Unlock()
		live.record(m)
		return
	}
	if !a.released && sensorTopicsSelect(a.topics, m) {
		a.ring.add(m)
	}
	a.mu.Unlock()
}

// sampleClock reads the wall clock against the episode's clock and keeps the
// samples that cover the ring, with one before its oldest message.
func (a *armedSensorCampaign) sampleClock() {
	sample, err := a.clock()
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released {
		return
	}
	// A reader takes a sample that does not follow the one before it for a
	// clock that jumped.
	if n := len(a.clocks); n > 0 && clockSampleBootNanos(sample) <= clockSampleBootNanos(a.clocks[n-1]) {
		return
	}
	a.clocks = append(a.clocks, sample)
	// The ring ages by the clock too, so a sensor gone silent does not leave
	// its last readings in memory.
	a.ring.newest = max(a.ring.newest, sample.TargetNanos)
	a.ring.evict()
	cutoff := a.ring.cutoff() - sensorClockSampleInterval.Nanoseconds()
	for len(a.clocks) > 0 && a.clocks[0].TargetNanos < cutoff {
		a.clocks = a.clocks[1:]
	}
}

func (a *armedSensorCampaign) keepSampling() {
	defer close(a.samplerDone)
	ticker := time.NewTicker(sensorClockSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.samplerStop:
			return
		case <-ticker.C:
			a.sampleClock()
		}
	}
}

func (a *armedSensorCampaign) endSampling() {
	a.stopSampling.Do(func() { close(a.samplerStop) })
	<-a.samplerDone
}

// release lets go of the tap and of what was kept. A campaign whose ring was
// written into a recording has nothing left to release: the tap is the
// recording's.
func (a *armedSensorCampaign) release() {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.released || a.live != nil {
		a.mu.Unlock()
		return
	}
	a.released = true
	a.ring, a.clocks = sensorPreRollRing{}, nil
	a.mu.Unlock()
	a.remove()
	a.endSampling()
}

// handOver writes the campaign's pre-roll into c's bag, the messages that
// arrived in the buffer before c's trigger and whatever has arrived since, in
// the order they arrived, and leaves c recording through the campaign's tap.
// The caller holds the campaign alone (takeArmed), and c is not yet recording.
func (a *armedSensorCampaign) handOver(c *sensorROS2Capture) {
	a.endSampling()
	opens := c.trigger - a.buffer.Nanoseconds()

	a.mu.Lock()
	a.topics = c.topics
	a.ring.hold(opens)
	messages := a.ring.take()
	clocks := a.clocks
	a.clocks = nil
	a.mu.Unlock()

	c.mu.Lock()
	for _, sample := range clocks {
		if sample.TargetNanos >= opens-sensorClockSampleInterval.Nanoseconds() {
			c.writeClockSample(sample)
		}
	}
	// Two channels publish on their own goroutines, so their messages may
	// have reached the ring a little out of the order they arrived in.
	sort.SliceStable(messages, func(i, j int) bool { return messages[i].Arrival.Before(messages[j].Arrival) })
	for _, m := range messages {
		if !sensorTopicsSelect(c.topics, m) {
			continue
		}
		c.write(m)
		if ch := c.channels[m.Topic]; ch != nil && m.Type != ros2sensor.TimingType && m.Taken.UnixNano() < c.trigger {
			ch.preRoll++
		}
	}
	c.mu.Unlock()

	// Messages keep arriving while the ring is written. They wait in the
	// ring, and the tap writes straight into the bag only once the ring is
	// found empty under the lock the tap takes.
	for {
		a.mu.Lock()
		messages = a.ring.take()
		if len(messages) == 0 {
			a.live = c
			capped := a.ring.cappedAt != 0 && a.ring.cappedAt >= opens
			limit := a.ring.limitBytes
			a.ring = sensorPreRollRing{}
			a.mu.Unlock()
			c.mu.Lock()
			c.preRoll = &sensorPreRollReport{buffer: a.buffer, armedShort: a.armedAt > opens, capped: capped, limitBytes: limit}
			c.mu.Unlock()
			c.remove = a.remove
			return
		}
		a.mu.Unlock()
		c.mu.Lock()
		for _, m := range messages {
			if sensorTopicsSelect(c.topics, m) {
				c.write(m)
			}
		}
		c.mu.Unlock()
	}
}

// sensorPreRollReport is what an episode says of the pre-roll it opened with.
type sensorPreRollReport struct {
	buffer time.Duration
	// armedShort: the campaign was armed after the buffer's window opened.
	armedShort bool
	// capped: the byte cap cost messages of the buffer's window.
	capped     bool
	limitBytes int
}

// note is the manifest's account of one source's pre-roll: what was asked,
// what was kept, and why that is less when it is. ch is the source's channel
// in the recording, nil when it has none.
func (r *sensorPreRollReport) note(ch *sensorROS2Channel, trigger int64) string {
	note := fmt.Sprintf("sensor pre-roll: requested %s buffer, ", r.buffer)
	if ch == nil || ch.preRoll == 0 {
		note += "but no reading was buffered before the trigger; the recording opens at the trigger"
	} else {
		note += fmt.Sprintf("flushed %d message(s) reaching %s before the trigger", ch.preRoll, time.Duration(trigger-ch.earliest))
	}
	var why []string
	if r.armedShort {
		why = append(why, "armed less than the buffer before the trigger")
	}
	if r.capped {
		why = append(why, fmt.Sprintf("the %d MiB pre-roll ring cap bounded the retained window below the requested buffer", r.limitBytes>>20))
	}
	if len(why) > 0 {
		note += "; " + strings.Join(why, " and ") + ", so achieved pre-roll is shorter than requested"
	}
	return note
}
