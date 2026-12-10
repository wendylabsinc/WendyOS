package ros2sensor

import (
	"sort"
	"strings"
	"time"
)

// TopicPrefix starts the name of every topic of a paired SensorLink source,
// and DeviceTopicPrefix that of every topic of a sensor attached to this
// device. This package publishes no other topic.
const (
	TopicPrefix       = "/sensorlink/"
	DeviceTopicPrefix = "/wendy_device/"
)

// TopicsPattern is a regular expression that matches the whole name of
// every topic this package publishes and of no other.
const TopicsPattern = "^/(sensorlink|wendy_device)/.*"

// TimingType is the message type of a channel's timing topic.
const TimingType = timingROSType

// IsBridgeTopic reports whether a ROS 2 topic is one this package publishes: a
// channel's readings or its timing.
func IsBridgeTopic(topic string) bool {
	return strings.HasPrefix(topic, TopicPrefix) || strings.HasPrefix(topic, DeviceTopicPrefix)
}

// TimingTopic names the topic that says how the time of each frame published
// on a channel's topic is known.
func TimingTopic(topic string) string { return topic + timingSuffix }

// Topic is one open sensor channel as ROS 2 sees it.
type Topic struct {
	// Name is the topic of the channel's readings; Type is its message type,
	// such as "sensor_msgs/msg/Image".
	Name, Type string
	// Grid is how each reading lays out as a grid of values, nil for a
	// channel whose readings are not one. A grid is what can be drawn.
	Grid *Grid
}

// Message is one message the bridge built, as it goes on the wire.
type Message struct {
	// Topic is a channel's topic or its timing topic, and Type the message
	// type published there.
	Topic, Type string
	// Data is the serialized message, encapsulation header included. It is
	// shared with the publishers and must not be changed.
	Data []byte
	// Taken is when the reading was taken, placed on this device's clock.
	// Arrival is when its frame reached this device, on the same clock.
	Taken, Arrival time.Time
	// Grid and Values are set for a reading that is a grid of values: how it
	// is laid out, and its bytes as the source sent them, which must not be
	// changed either. Both are nil for any other message.
	Grid   *Grid
	Values []byte
}

// Topics lists the open channels, by topic name.
func (b *Bridge) Topics() []Topic {
	b.mu.Lock()
	topics := make([]Topic, 0, len(b.topics))
	for name, c := range b.topics {
		topics = append(topics, Topic{Name: name, Type: c.enc.rosType, Grid: c.enc.grid})
	}
	b.mu.Unlock()
	sort.Slice(topics, func(i, j int) bool { return topics[i].Name < topics[j].Name })
	return topics
}

// Tap hands fn every message the bridge builds from now on, for every
// channel, whether or not a ROS 2 app is running to receive it. For each
// frame the timing message comes first, then the readings in order. fn runs
// on the path that publishes the frame, so it must not block. The returned
// function removes the tap.
func (b *Bridge) Tap(fn func(Message)) (remove func()) {
	b.mu.Lock()
	if b.taps == nil {
		b.taps = map[uint64]func(Message){}
	}
	b.nextTap++
	id := b.nextTap
	b.taps[id] = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.taps, id)
		b.mu.Unlock()
	}
}

// tap hands one frame's messages to the taps.
func (c *Channel) tap(taps []func(Message), timingMessage []byte, messages []message, when timing, arrival time.Time) {
	for _, fn := range taps {
		if timingMessage != nil {
			fn(Message{Topic: TimingTopic(c.topic), Type: TimingType, Data: timingMessage, Taken: when.stamp, Arrival: arrival})
		}
		for _, m := range messages {
			msg := Message{Topic: c.topic, Type: c.enc.rosType, Data: m.data, Taken: m.taken, Arrival: arrival}
			if m.values != nil {
				msg.Grid, msg.Values = c.enc.grid, m.values
			}
			fn(msg)
		}
	}
}
