//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// One camera worker owns one authenticated device tunnel. The worker serializes
// requests and pulls chunks only as fast as its player consumes them.
type agentCamera struct {
	robot   v2.WendyUnitreeRobotService_StreamClient
	cutoff  int64
	started bool
	stream  agentpb.WendyVideoService_StreamVideoClient
}

type cameraChunk []byte

func (c *agentCamera) handle(life context.Context, conn *grpcclient.AgentConnection, r request) (any, error) {
	switch r.Method {
	case "camera-list":
		ctx, cancel := context.WithTimeout(life, 20*time.Second)
		defer cancel()
		result, err := conn.VideoService.ListVideoDevices(ctx, &agentpb.ListVideoDevicesRequest{})
		if err != nil {
			return nil, err
		}
		devices := make([]fields, 0, len(result.GetDevices()))
		for _, device := range result.GetDevices() {
			devices = append(devices, fields{"id": device.GetId(), "description": device.GetName(), "device_path": device.GetPath()})
		}
		return devices, nil
	case "camera-start":
		var p struct {
			ID     *uint32
			Serial string
		}
		if err := json.Unmarshal(r.Params, &p); err != nil || (p.ID == nil) == (p.Serial == "") {
			return nil, errors.New("Select a camera first")
		}
		if c.stream != nil || c.robot != nil {
			return nil, errors.New("Camera stream already open")
		}
		if p.Serial != "" {
			clock, err := v2.NewWendyTimeSyncServiceClient(conn.Conn).GetClock(life, &v2.GetClockRequest{})
			if err != nil {
				return nil, err
			}
			if clock.GetUnixNanos() <= 0 {
				return nil, errors.New("Go2 gateway clock unavailable")
			}
			c.cutoff = clock.GetUnixNanos()
			c.robot, err = v2.NewWendyUnitreeRobotServiceClient(conn.Conn).Stream(life, &v2.UnitreeStreamRequest{Serial: p.Serial, Video: true})
			return err == nil, err
		}
		stream, err := conn.VideoService.StreamVideo(life, &agentpb.StreamVideoRequest{DeviceId: *p.ID})
		if err != nil {
			return nil, err
		}
		c.stream = stream
		return true, nil
	case "camera-read":
		if c.robot != nil {
			for {
				msg, err := c.robot.Recv()
				if err != nil {
					return nil, err
				}
				frame := msg.GetVideo()
				if frame.GetReceivedUnixNanos() <= c.cutoff || len(frame.GetAnnexb()) == 0 {
					continue
				}
				c.cutoff = frame.GetReceivedUnixNanos()
				if !c.started {
					reader, _ := h264reader.NewReader(bytes.NewReader(frame.GetAnnexb()))
					for {
						nal, e := reader.NextNAL()
						if e != nil {
							break
						}
						if nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr {
							c.started = true
							break
						}
					}
				}
				if c.started {
					return cameraChunk(frame.GetAnnexb()), nil
				}
			}
		}
		if c.stream == nil {
			return nil, errors.New("Open a camera stream first")
		}
		frame, err := c.stream.Recv()
		if err != nil {
			return nil, err
		}
		if frame.GetCodec() != agentpb.VideoCodec_VIDEO_CODEC_H264 {
			return nil, errors.New("The device returned a different codec than the requested H.264 stream")
		}
		return cameraChunk(frame.GetData()), nil
	default:
		return nil, errors.New("Unknown camera request")
	}
}
