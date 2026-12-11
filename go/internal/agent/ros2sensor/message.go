// Package ros2sensor publishes the generic sensor channels of paired
// SensorLink sources, and of sensors attached to the device itself, as ROS 2
// topics inside every ROS 2 app on the device.
//
// Cameras and microphones are delivered to apps as devices, behind the camera
// and audio entitlements. A generic sensor channel (a temperature, an IMU) has
// no device to appear as, so it is published instead: one topic per channel,
// /sensorlink/<source>/<channel> for a paired source and
// /wendy_device/<device>/<channel> for a sensor attached to this device.
package ros2sensor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/rtps/cdr"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// schemaTemperature is one little-endian float32 per sample, in degrees
// Celsius.
const schemaTemperature = "wendy.temperature.celsius.f32le.v1"

// schemaThermalGrid is one frame of an MLX90642 thermal camera: 24 rows of 32
// little-endian int16 readings, each degrees Celsius times 50.
const schemaThermalGrid = "dev.wendy.mlx90642.celsius-times50.v1"

// SchemaThermalGrid is one grid of temperatures of the size its source
// states: rows of little-endian int16 readings, each degrees Celsius times 50,
// with -32768 where a pixel has no reading.
const SchemaThermalGrid = "wendy.thermal.grid.celsius-times50.s16le.v1"

// Grid says how a schema lays one reading out as a grid of values: Height
// rows of Width little-endian signed 16-bit values, each a temperature in
// degrees Celsius times PerDegreeCelsius. It is all a consumer needs to read
// the values, or to draw them, without knowing which sensor sent them.
type Grid struct {
	Width, Height int
	// PerDegreeCelsius is how much a value rises for one degree Celsius.
	PerDegreeCelsius float64
	// NoReading, when HasNoReading, is the value of a pixel that holds no
	// temperature.
	NoReading    int16
	HasNoReading bool
}

// Bytes is the size of one reading of the grid.
func (g *Grid) Bytes() int { return g.Width * g.Height * 2 }

// message is one serialized ROS 2 message and when its reading was taken.
type message struct {
	data  []byte
	taken time.Time
	// values are the reading's own bytes when its schema is a Grid.
	values []byte
}

// encoding turns the payload of one SensorLink frame into ROS 2 messages.
type encoding struct {
	// ddsType is the type name on the wire; rosType is how ROS 2 tools show it.
	ddsType, rosType string
	// encode returns the serialized messages for one frame. stamp is when the
	// frame's first reading was taken and period the time between readings,
	// zero when the source does not say. It may return both messages and an
	// error when only part of the frame was usable.
	encode func(stamp time.Time, period time.Duration, payload []byte) ([]message, error)
	// grid is how a reading lays out as a grid, nil when the schema is none.
	grid *Grid
}

// frames are the names a message header can carry: the paired source, and the
// channel's own topic without its leading slash.
type frames struct{ source, channel string }

// typedSchema is one sensor schema that has a standard ROS 2 message.
type typedSchema struct {
	schema string
	// sampleBytes is the reading size the schema must be declared with, or
	// zero when any is accepted.
	sampleBytes      uint32
	ddsType, rosType string
	encode           func(stamp time.Time, period time.Duration, ids frames, payload []byte) ([]message, error)
	// grid is set for a schema whose reading is a grid of values, in place of
	// encode: its scale is stated here and nowhere else, and its size too
	// unless that is zero, which leaves the size to the source.
	grid *Grid
}

// typedSchemas maps the sensor schemas this agent knows to their ROS 2
// messages. A new kind of sensor is one more row here, and its message
// definition under msgdefs.
var typedSchemas = []typedSchema{
	{schema: schemaTemperature, sampleBytes: 4,
		ddsType: "sensor_msgs::msg::dds_::Temperature_", rosType: "sensor_msgs/msg/Temperature",
		encode: func(stamp time.Time, period time.Duration, ids frames, payload []byte) ([]message, error) {
			return encodeTemperature(stamp, period, ids.source, payload)
		}},
	{schema: schemaThermalGrid,
		ddsType: "sensor_msgs::msg::dds_::Image_", rosType: "sensor_msgs/msg/Image",
		grid: &Grid{Width: 32, Height: 24, PerDegreeCelsius: 50}},
	{schema: SchemaThermalGrid,
		ddsType: "sensor_msgs::msg::dds_::Image_", rosType: "sensor_msgs/msg/Image",
		grid: &Grid{PerDegreeCelsius: 50, NoReading: math.MinInt16, HasNoReading: true}},
}

// gridOf is the grid a schema's readings are laid out as, nil when none.
func gridOf(schema string) *Grid {
	for _, row := range typedSchemas {
		if row.schema == schema {
			return row.grid
		}
	}
	return nil
}

// rawBytes is the message of every schema typedSchemas does not list.
var rawBytes = typedSchema{ddsType: "std_msgs::msg::dds_::UInt8MultiArray_", rosType: "std_msgs/msg/UInt8MultiArray"}

// encodingFor picks the ROS 2 message for a sensor channel. A schema this
// agent knows becomes its standard message; anything else is published as the
// bytes the source sent. frameID names the paired source and topic is the
// channel's topic; which of them a header carries is up to the message.
func encodingFor(f *sensorlinkpb.SensorFormat, frameID, topic string) encoding {
	// A SensorLink descriptor has nowhere to state a grid's size.
	return encodingOf(f.GetSchema(), f.GetSampleBytes(), 0, 0, frameID, topic)
}

// encodingOf is encodingFor a schema by name. width and height are the size
// the source states for a grid whose schema leaves it to the source; such a
// grid with no size stated is published as its bytes.
func encodingOf(schema string, sampleBytes uint32, width, height int, frameID, topic string) encoding {
	ids := frames{source: frameID, channel: strings.TrimPrefix(topic, "/")}
	for _, row := range typedSchemas {
		if row.schema != schema || row.sampleBytes != 0 && row.sampleBytes != sampleBytes {
			continue
		}
		if grid := row.grid; grid != nil {
			if grid.Width == 0 {
				if width <= 0 || height <= 0 {
					break
				}
				sized := *grid
				sized.Width, sized.Height = width, height
				grid = &sized
			}
			return encoding{ddsType: row.ddsType, rosType: row.rosType, grid: grid,
				encode: func(stamp time.Time, _ time.Duration, payload []byte) ([]message, error) {
					return encodeGrid(stamp, ids.channel, grid, payload)
				}}
		}
		return encoding{ddsType: row.ddsType, rosType: row.rosType,
			encode: func(stamp time.Time, period time.Duration, payload []byte) ([]message, error) {
				return row.encode(stamp, period, ids, payload)
			}}
	}
	return encoding{ddsType: rawBytes.ddsType, rosType: rawBytes.rosType,
		encode: func(stamp time.Time, _ time.Duration, payload []byte) ([]message, error) {
			return []message{{data: encodeBytes(schema, payload), taken: stamp}}, nil
		}}
}

// encodeTemperature serializes one sensor_msgs/msg/Temperature per float32
// reading in payload. stamp is when the first reading was taken; each later
// one is stamped a period after the one before, as the source took them.
// Variance is 0, which ROS 2 defines as unknown.
func encodeTemperature(stamp time.Time, period time.Duration, frameID string, payload []byte) ([]message, error) {
	if len(payload) == 0 || len(payload)%4 != 0 {
		return nil, fmt.Errorf("temperature frame of %d bytes is not a whole number of 4-byte samples", len(payload))
	}
	var out []message
	var bad error
	for off := 0; off < len(payload); off += 4 {
		celsius := float64(math.Float32frombits(binary.LittleEndian.Uint32(payload[off:])))
		if math.IsNaN(celsius) || math.IsInf(celsius, 0) {
			bad = errors.New("temperature sample is not a finite number")
			continue
		}
		taken := stamp.Add(time.Duration(off/4) * period)
		e := cdr.NewEncoder()
		e.Int32(int32(taken.Unix())) // std_msgs/Header: stamp, then frame_id
		e.Uint32(uint32(taken.Nanosecond()))
		e.String(frameID)
		e.Float64(celsius)
		e.Float64(0)
		out = append(out, message{data: e.Payload(), taken: taken})
	}
	return out, bad
}

// encodeGrid serializes one sensor_msgs/msg/Image holding a grid exactly as
// the sensor sent it: 16SC1 is one signed 16-bit value per pixel, and the
// bytes are little-endian already, so nothing is converted and a subscriber
// divides a pixel by the grid's scale to get degrees Celsius.
func encodeGrid(stamp time.Time, frameID string, grid *Grid, payload []byte) ([]message, error) {
	if len(payload) != grid.Bytes() {
		return nil, fmt.Errorf("thermal grid frame of %d bytes is not one %dx%d grid of %d bytes", len(payload), grid.Width, grid.Height, grid.Bytes())
	}
	e := cdr.NewEncoder()
	e.Int32(int32(stamp.Unix())) // std_msgs/Header: stamp, then frame_id
	e.Uint32(uint32(stamp.Nanosecond()))
	e.String(frameID)
	e.Uint32(uint32(grid.Height))
	e.Uint32(uint32(grid.Width))
	e.String("16SC1")
	e.Uint8(0)                       // is_bigendian
	e.Uint32(uint32(grid.Width) * 2) // step: bytes in one row
	e.Bytes(payload)
	return []message{{data: e.Payload(), taken: stamp, values: payload}}, nil
}

// encodeBytes serializes a std_msgs/msg/UInt8MultiArray holding payload as
// one dimension. The dimension's label carries the channel's schema, so a
// subscriber can tell what the bytes are.
func encodeBytes(schema string, payload []byte) []byte {
	e := cdr.NewEncoder()
	e.Uint32(1) // layout.dim
	e.String(schema)
	e.Uint32(uint32(len(payload))) // size
	e.Uint32(uint32(len(payload))) // stride
	e.Uint32(0)                    // layout.data_offset
	e.Bytes(payload)
	return e.Payload()
}

// topicFor names the ROS 2 topic of a channel: /sensorlink/<source>/<channel>.
// The source is the name it was paired under, or its identity when it has
// none; the channel is the name the source gave it, or its number.
func topicFor(sourceName, sourceKey, channelName string, channelID uint32) string {
	return "/sensorlink/" + sourceToken(sourceName, sourceKey) + "/" + channelToken(channelName, channelID)
}

func sourceToken(name, key string) string {
	for _, candidate := range []string{name, key} {
		if token := nameToken(candidate); token != "" {
			return token
		}
	}
	return "source"
}

func channelToken(name string, id uint32) string {
	if token := nameToken(name); token != "" {
		return token
	}
	return fmt.Sprintf("channel_%d", id)
}

// maxToken bounds one token of a topic name. A ROS 2 topic name may be 255
// characters long, and a topic here has two tokens and a suffix.
const maxToken = 64

// nameToken turns free text into one valid token of a ROS 2 name: letters,
// digits and single underscores, not starting with a digit and not starting
// or ending with an underscore, cut to maxToken characters. It returns ""
// when nothing usable is left.
func nameToken(s string) string {
	var b strings.Builder
	pending := false
	for _, r := range s {
		// Room for this character, an underscore before it and a leading x.
		if b.Len()+3 > maxToken {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if pending && b.Len() > 0 {
				b.WriteByte('_')
			}
			pending = false
			b.WriteRune(r)
			continue
		}
		pending = true
	}
	token := b.String()
	if token != "" && token[0] >= '0' && token[0] <= '9' {
		return "x" + token
	}
	return token
}
