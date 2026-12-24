package hardware

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

type SensorTemperature struct {
	Name        string
	Celsius     float64
	TimestampUs uint64
	Sequence    uint32
}

// TemperatureClient is the WendyCom subset required for one sample.
type TemperatureClient interface {
	GetSensorManifest(time.Duration) (*sensorlinkpb.SensorManifest, error)
	SensorLinkSubscribe([]uint32, time.Duration) error
	SensorLinkUnsubscribe([]uint32, time.Duration) error
	AddSensorDataListener(func(*sensorlinkpb.SensorData)) func()
	Done() <-chan struct{}
	Close() error
}

// ReadSensorTemperature subscribes for one sample. Supply a dedicated client:
// cancellation or an unconfirmed unsubscribe closes that connection to retire
// the producer, since WendyCom's blocking control calls have no context.
func ReadSensorTemperature(ctx context.Context, client TemperatureClient) (sample SensorTemperature, err error) {
	if err := ctx.Err(); err != nil {
		return sample, err
	}
	// Three-hop BLE can queue a control exchange behind routing and TLS work.
	// Keep the ordinary management budget while cancellation still interrupts
	// the blocking SDK request promptly and retires any uncertain producer.
	cancelled := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelled)
		_ = client.Close()
	})
	defer func() {
		if !stopCancel() {
			<-cancelled
		}
	}()
	manifest, err := client.GetSensorManifest(10 * time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return sample, ctx.Err()
		}
		return sample, fmt.Errorf("SensorLink manifest: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return sample, err
	}
	var selected *sensorlinkpb.SensorDescriptor
	for _, channel := range manifest.GetSensors() {
		if channel.GetSensor().GetSchema() == "wendy.temperature.celsius.f32le.v1" && channel.GetSensor().GetSampleBytes() == 4 {
			selected = channel
			break
		}
	}
	if selected == nil {
		return sample, errors.New("this device does not advertise a SensorLink temperature channel")
	}
	frames := make(chan *sensorlinkpb.SensorData, 1)
	remove := client.AddSensorDataListener(func(frame *sensorlinkpb.SensorData) {
		if frame.GetChannelId() != selected.GetChannelId() {
			return
		}
		copy := &sensorlinkpb.SensorData{ChannelId: frame.GetChannelId(), FrameSeq: frame.GetFrameSeq(), ChunkSeq: frame.GetChunkSeq(), TsUs: frame.GetTsUs(), Flags: frame.GetFlags()}
		if len(frame.GetPayload()) == 4 {
			copy.Payload = append([]byte(nil), frame.GetPayload()...)
		}
		select {
		case frames <- copy:
		default:
		}
	})
	defer remove()
	channels := []uint32{selected.GetChannelId()}
	// An acknowledgement may be lost after the source accepted Subscribe.
	// Retire the subscription even on an uncertain setup/cancellation result.
	defer func() {
		if cleanup := client.SensorLinkUnsubscribe(channels, 5*time.Second); cleanup != nil {
			// A lost stop acknowledgement leaves producer ownership uncertain.
			// Closing WendyCom retires that subscription at the source and
			// lets normal connection monitoring report the lost session.
			_ = client.Close()
			err = errors.Join(err, fmt.Errorf("SensorLink unsubscribe: %w", cleanup))
		}
	}()
	if err := client.SensorLinkSubscribe(channels, 10*time.Second); err != nil {
		return sample, fmt.Errorf("SensorLink subscribe: %w", err)
	}
	select {
	case frame := <-frames:
		if frame.GetChunkSeq() != 0 || frame.GetFlags()&2 == 0 || len(frame.GetPayload()) != 4 || frame.GetTsUs() == 0 {
			return sample, errors.New("invalid SensorLink temperature sample")
		}
		value := float64(math.Float32frombits(binary.LittleEndian.Uint32(frame.GetPayload())))
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return sample, errors.New("invalid SensorLink temperature value")
		}
		return SensorTemperature{Name: selected.GetName(), Celsius: value, TimestampUs: frame.GetTsUs(), Sequence: frame.GetFrameSeq()}, nil
	case <-ctx.Done():
		return sample, ctx.Err()
	case <-client.Done():
		return sample, errors.New("SensorLink connection closed before a sample arrived")
	}
}
