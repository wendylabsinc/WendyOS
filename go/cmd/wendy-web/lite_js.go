//go:build js && wasm

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	sensor "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/protobuf/encoding/protojson"
)

type liteDevice struct {
	conn      net.Conn
	wire      *litetopology.DeviceWire
	mu        sync.Mutex
	next      uint32
	manifest  *sensor.SensorManifest
	frames    chan *sensorlink.SensorFrame
	streamErr error
}

func newLiteDevice(conn net.Conn) *liteDevice {
	return &liteDevice{conn: conn, wire: litetopology.NewDeviceWire(conn)}
}

// A device can start sending sensor chunks before it acknowledges Subscribe.
func (d *liteDevice) command(cmd *pb.WendyComCommand, chunk func(*sensor.SensorData)) (*pb.WendyComResponse, error) {
	if err := d.conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return nil, err
	}
	d.next++
	cmd.RequestId = d.next
	if err := d.wire.SendCommand(cmd); err != nil {
		return nil, err
	}
	for {
		msg, err := d.wire.Receive()
		if err != nil {
			return nil, err
		}
		if data := msg.GetSensorData(); data != nil && chunk != nil {
			chunk(data)
		}
		if res := msg.GetResponse(); res != nil && res.RequestId == cmd.RequestId {
			if res.Result != pb.WendyComResult_WENDY_COM_RESULT_OK {
				return nil, fmt.Errorf("Wendy Lite returned %s", res.Result)
			}
			return res, nil
		}
	}
}

func (d *liteDevice) sources() ([]fields, error) {
	res, err := d.command(&pb.WendyComCommand{Params: &pb.WendyComCommand_SensorLinkGetManifest{SensorLinkGetManifest: &sensor.GetSensorManifest{}}}, nil)
	if err != nil {
		return nil, err
	}
	d.manifest = res.GetSensorLinkManifest()
	if d.manifest == nil {
		return nil, errors.New("Wendy Lite omitted the SensorLink manifest")
	}
	out := []fields{}
	for _, ch := range d.manifest.Sensors {
		kind := "sensor"
		if ch.GetVideo() != nil {
			kind = "video"
		} else if ch.GetAudio() != nil {
			kind = "audio"
		}
		raw, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(ch)
		if err != nil {
			return nil, err
		}
		out = append(out, fields{"id": fmt.Sprint(ch.ChannelId), "name": ch.Name, "kind": kind, "sensorLink": json.RawMessage(raw)})
	}
	return out, nil
}

func (d *liteDevice) handle(ctx context.Context, r request) (any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.Method == "lite-camera-frame" {
		if d.frames == nil {
			return nil, errors.New("Select a SensorLink camera first")
		}
		select {
		case frame, ok := <-d.frames:
			if !ok {
				return nil, d.streamErr
			}
			return fields{"jpeg": frame.Payload, "sequence": frame.Seq, "timestampUs": fmt.Sprint(frame.TsUs)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.frames != nil {
		return nil, errors.New("The Wendy Lite connection is streaming camera frames")
	}
	switch r.Method {
	case "lite-camera-start":
		var p struct{ Channel *uint32 }
		if err := json.Unmarshal(r.Params, &p); err != nil || p.Channel == nil {
			return nil, errors.New("Select a SensorLink channel")
		}
		for _, ch := range d.manifest.GetSensors() {
			if ch.ChannelId == *p.Channel && ch.GetVideo().GetCodec() == sensor.VideoFormat_MJPEG {
				return true, d.startCamera(ctx, *p.Channel)
			}
		}
		return nil, errors.New("This channel did not advertise MJPEG video")
	case "data-sources":
		rows, err := d.sources()
		return fields{"sources": rows}, err
	case "device-operation":
		var op deviceOperation
		if err := json.Unmarshal(r.Params, &op); err != nil {
			return nil, err
		}
		switch op.Action {
		case "versions":
			res, err := d.command(&pb.WendyComCommand{Params: &pb.WendyComCommand_GetDeviceInfo{GetDeviceInfo: &pb.WendyComGetDeviceInfoParams{}}}, nil)
			if err != nil {
				return nil, err
			}
			i := res.GetDeviceInfo()
			if i == nil {
				return nil, errors.New("Wendy Lite omitted device information")
			}
			return fields{"os": i.Os, "osVersion": i.OsVersion, "architecture": i.CpuArchitecture, "target": i.Target, "board": i.Board, "wasmAppSupport": i.WasmAppSupport, "nativeAppSupport": i.NativeAppSupport}, nil
		case "sensors":
			rows, err := d.sources()
			return fields{"sources": rows}, err
		case "network":
			res, err := d.command(&pb.WendyComCommand{Params: &pb.WendyComCommand_NetGet{NetGet: &pb.WendyComNetGetParams{}}}, nil)
			if err != nil {
				return nil, err
			}
			if res.GetNetStatus() == nil {
				return nil, errors.New("Wendy Lite omitted network status")
			}
			raw, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(res.GetNetStatus())
			return json.RawMessage(raw), err
		}
		return nil, fmt.Errorf("Wendy Lite does not support %s in Bridge", op.Action)
	default:
		return nil, errors.New("This operation requires a WendyOS agent. Wendy Lite provides firmware, network status and SensorLink channels.")
	}
}

func (d *liteDevice) startCamera(ctx context.Context, channel uint32) error {
	frames := make(chan *sensorlink.SensorFrame, 1)
	var asm sensorlink.Assembler
	offer := func(chunk *sensor.SensorData) {
		if chunk == nil || chunk.ChannelId != channel {
			return
		}
		f := asm.Add(chunk)
		if f == nil {
			return
		}
		select {
		case <-frames:
		default:
		}
		frames <- f
	}
	_, err := d.command(&pb.WendyComCommand{Params: &pb.WendyComCommand_SensorLinkSubscribe{SensorLinkSubscribe: &sensor.Subscribe{ChannelId: []uint32{channel}}}}, offer)
	if err != nil {
		return err
	}
	d.frames = frames
	go func() {
		defer close(frames)
		defer d.conn.Close()
		for ctx.Err() == nil {
			if err := d.conn.SetReadDeadline(time.Now().Add(12 * time.Second)); err != nil {
				d.streamErr = err
				return
			}
			msg, err := d.wire.Receive()
			if err != nil {
				d.streamErr = fmt.Errorf("SensorLink camera stopped: %w", err)
				return
			}
			offer(msg.GetSensorData())
		}
		d.streamErr = ctx.Err()
	}()
	return nil
}
