package services

import (
	"context"
	"encoding/binary"
	"math"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
)

// The temperatures a USB thermal camera measures are sensor data, not video:
// each frame of them goes to the sensor bridge as one reading of a grid, on a
// topic of the camera's own, and from there to the ROS 2 apps that hold
// sensor-read and to the campaigns that name the topic.

// Vars so tests can shorten them.
var (
	// usbThermalPlugPoll is how often the attached cameras are listed again.
	// Listing reads sysfs only.
	usbThermalPlugPoll = 2 * time.Second
	// usbThermalWantedPoll is how often a camera's topic is asked whether
	// anything reads it.
	usbThermalWantedPoll = 500 * time.Millisecond
	// usbThermalIdleGrace is how long a camera keeps running after the last
	// reader of its topic has gone. Its start takes about four seconds, which
	// a campaign that arms again between two episodes should not wait out.
	usbThermalIdleGrace = 5 * time.Second
)

// usbThermalChannel is the bridge channel name of a camera's temperatures.
const usbThermalChannel = "temperature"

// deviceSensorBridge is the part of the sensor bridge that takes a sensor
// attached to this device.
type deviceSensorBridge interface {
	OpenDeviceChannel(ros2sensor.DeviceSensor) (*ros2sensor.Channel, error)
}

// USBThermalSensors keeps one sensor on the bridge for each attached USB
// thermal camera: its topic is open while the camera is plugged in, and the
// camera runs while something reads the topic.
type USBThermalSensors struct {
	logger *zap.Logger
	driver usbThermalDriver
	bridge deviceSensorBridge
}

func NewUSBThermalSensors(logger *zap.Logger, driver usbThermalDriver, bridge deviceSensorBridge) *USBThermalSensors {
	return &USBThermalSensors{logger: logger, driver: driver, bridge: bridge}
}

// Run keeps the sensors in step with the attached cameras until ctx ends,
// then closes every topic and waits for every reader to have left its camera.
func (u *USBThermalSensors) Run(ctx context.Context) {
	type attached struct {
		stop context.CancelFunc
		done chan struct{}
	}
	cameras := map[string]attached{}
	refused := map[string]bool{}
	detach := func(stableID string) {
		cameras[stableID].stop()
		<-cameras[stableID].done
		delete(cameras, stableID)
	}
	ticker := time.NewTicker(usbThermalPlugPoll)
	defer ticker.Stop()
	for {
		present := map[string]bool{}
		for _, l := range u.driver.List() {
			present[l.StableID] = true
			if _, known := cameras[l.StableID]; known {
				continue
			}
			channel, err := u.bridge.OpenDeviceChannel(ros2sensor.DeviceSensor{
				Key: l.StableID, Device: l.Model, Channel: usbThermalChannel,
				Schema: ros2sensor.SchemaThermalGrid, Width: l.Layout.Width, Height: l.Layout.Height,
			})
			if err != nil {
				if !refused[l.StableID] {
					refused[l.StableID] = true
					u.logger.Warn("the temperatures of a USB thermal camera are not published", zap.String("camera", l.StableID), zap.Error(err))
				}
				continue
			}
			cameraCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			cameras[l.StableID] = attached{stop: stop, done: done}
			go func() {
				defer close(done)
				defer channel.Close() //nolint:errcheck
				u.read(cameraCtx, l, channel)
			}()
		}
		for stableID := range cameras {
			if !present[stableID] {
				detach(stableID)
			}
		}
		select {
		case <-ctx.Done():
			for stableID := range cameras {
				detach(stableID)
			}
			return
		case <-ticker.C:
		}
	}
}

// read publishes a camera's temperatures while its topic is read, and leaves
// the camera alone while it is not, until ctx ends.
func (u *USBThermalSensors) read(ctx context.Context, l usbthermal.Listing, channel *ros2sensor.Channel) {
	ticker := time.NewTicker(usbThermalWantedPoll)
	defer ticker.Stop()
	refused := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !channel.Wanted() {
			continue
		}
		// The subscription is what keeps the camera streaming.
		reading, leave := context.WithCancel(ctx)
		frames, err := u.driver.SubscribeRaw(reading, l.StableID)
		if err != nil {
			leave()
			if !refused {
				refused = true
				u.logger.Warn("reading a USB thermal camera's temperatures failed; trying again while its topic is read", zap.String("camera", l.StableID), zap.Error(err))
			}
			continue
		}
		refused = false
		u.publish(reading, channel, frames, ticker.C)
		leave()
	}
}

// publish writes each frame as a reading until the frames end or nothing has
// read the topic for usbThermalIdleGrace.
func (u *USBThermalSensors) publish(ctx context.Context, channel *ros2sensor.Channel, frames <-chan usbthermal.RawFrame, poll <-chan time.Time) {
	grid := channel.Grid()
	if grid == nil {
		return
	}
	values := make([]byte, grid.Bytes())
	var numbers frameCounter16
	wantedAt := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-poll:
			if channel.Wanted() {
				wantedAt = now
			} else if now.Sub(wantedAt) >= usbThermalIdleGrace {
				return
			}
		case frame, open := <-frames:
			if !open {
				return
			}
			if usbThermalGrid(frame, grid, values) {
				channel.WriteReading(frame.Timestamp, numbers.next(frame.Sequence), values)
			}
		}
	}
}

// usbThermalGrid writes a frame's temperatures into values as grid lays them
// out, and reports whether the frame is one such grid. The camera counts in
// 1/64 kelvin from absolute zero without a sign; the grid holds signed values
// of the scale its schema states, so each count is converted, and a count
// past what a value holds becomes the highest value.
func usbThermalGrid(frame usbthermal.RawFrame, grid *ros2sensor.Grid, values []byte) bool {
	rows := frame.Height / 2
	if frame.Width != grid.Width || rows != grid.Height || frame.BytesPerLine < 2*frame.Width || len(frame.Data) < frame.BytesPerLine*frame.Height {
		return false
	}
	for y := 0; y < rows; y++ {
		row := frame.Data[frame.BytesPerLine*(rows+y):]
		out := values[y*grid.Width*2:]
		for x := 0; x < grid.Width; x++ {
			counts := binary.LittleEndian.Uint16(row[2*x:])
			value := int16(math.MaxInt16)
			switch scaled := math.Round(usbthermal.CountsToCelsius(counts) * grid.PerDegreeCelsius); {
			case usbThermalNoReading(counts) && grid.HasNoReading:
				value = grid.NoReading
			case scaled < math.MaxInt16:
				value = int16(scaled)
			}
			binary.LittleEndian.PutUint16(out[2*x:], uint16(value))
		}
	}
	return true
}

// usbThermalNoReading reports the two counts the camera gives a pixel it has
// no temperature for.
func usbThermalNoReading(counts uint16) bool { return counts == 0 || counts == 0xFFFF }
