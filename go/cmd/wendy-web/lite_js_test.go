//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	sensor "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/protobuf/proto"
)

// Speak the firmware's framed WendyCom protocol on the far side of the tunnel.
func TestLite(t *testing.T) {
	client, board := net.Pipe()
	defer client.Close()
	defer board.Close()
	board.SetDeadline(time.Now().Add(5 * time.Second))
	device := newLiteDevice(client)
	jpeg := append([]byte{0xff, 0xd8}, bytes.Repeat([]byte{1}, 5000)...)
	jpeg = append(jpeg, 0xff, 0xd9)
	send := func(msg *pb.WendyComMessage) error {
		body, err := proto.Marshal(msg)
		if err != nil {
			return err
		}
		h := []byte{0xa5, 2, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint16(h[6:], uint16(len(body)))
		_, err = board.Write(append(h, body...))
		return err
	}
	done := make(chan error, 1)
	go func() {
		for {
			var h [8]byte
			if _, err := io.ReadFull(board, h[:]); err != nil {
				done <- err
				return
			}
			b := make([]byte, binary.BigEndian.Uint16(h[6:]))
			if _, err := io.ReadFull(board, b); err != nil {
				done <- err
				return
			}
			msg := new(pb.WendyComMessage)
			if err := proto.Unmarshal(b, msg); err != nil {
				done <- err
				return
			}
			cmd := msg.GetCommand()
			res := &pb.WendyComResponse{RequestId: cmd.RequestId}
			switch {
			case cmd.GetGetDeviceInfo() != nil:
				res.Data = &pb.WendyComResponse_DeviceInfo{DeviceInfo: &pb.WendyComDeviceInfo{Os: "wendy-lite", Board: "xiao", OsVersion: "test"}}
			case cmd.GetNetGet() != nil:
				res.Data = &pb.WendyComResponse_NetStatus{NetStatus: &pb.WendyComNetStatus{}}
			case cmd.GetSensorLinkGetManifest() != nil:
				res.Data = &pb.WendyComResponse_SensorLinkManifest{SensorLinkManifest: &sensor.SensorManifest{Sensors: []*sensor.SensorDescriptor{
					{ChannelId: 0, Name: "front", Format: &sensor.SensorDescriptor_Video{Video: &sensor.VideoFormat{Codec: sensor.VideoFormat_MJPEG}}},
					{ChannelId: 1, Name: "mic", Format: &sensor.SensorDescriptor_Audio{Audio: &sensor.AudioFormat{Codec: sensor.AudioFormat_PCM_S16LE}}},
				}}}
			case cmd.GetSensorLinkSubscribe() != nil:
				// Drop the end of frame 7. Frame 8's first chunk arrives before the ack.
				for _, seq := range []uint32{7, 8} {
					if err := send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_SensorData{SensorData: &sensor.SensorData{FrameSeq: seq, TsUs: 77, Payload: jpeg[:5000]}}}); err != nil {
						done <- err
						return
					}
				}
			default:
				res.Result = pb.WendyComResult_WENDY_COM_RESULT_BAD_STATE
			}
			if err := send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_Response{Response: res}}); err != nil {
				done <- err
				return
			}
			if cmd.GetSensorLinkSubscribe() != nil {
				done <- send(&pb.WendyComMessage{Msg: &pb.WendyComMessage_SensorData{SensorData: &sensor.SensorData{FrameSeq: 8, ChunkSeq: 1, Flags: 2, Payload: jpeg[5000:]}}})
				return
			}
		}
	}()
	call := func(method, params string) (any, error) {
		return device.handle(context.Background(), request{Method: method, Params: json.RawMessage(params)})
	}
	for _, tc := range []struct{ method, params, contains string }{
		{"device-operation", `{"action":"versions"}`, `"board":"xiao"`},
		{"device-operation", `{"action":"network"}`, `{`},
		{"data-sources", `{}`, `"codec":"MJPEG"`},
	} {
		got, err := call(tc.method, tc.params)
		b, _ := json.Marshal(got)
		if err != nil || !bytes.Contains(b, []byte(tc.contains)) {
			t.Fatalf("%s: %s %v", tc.method, b, err)
		}
	}
	if _, err := call("device-operation", `{"action":"deploy"}`); err == nil {
		t.Fatal("accepted Linux-only operation")
	}
	if _, err := call("lite-camera-start", `{"channel":1}`); err == nil {
		t.Fatal("accepted audio as camera")
	}
	if _, err := call("lite-camera-start", `{"channel":0}`); err != nil {
		t.Fatal(err)
	}
	got, err := call("lite-camera-frame", "{}")
	if err != nil {
		t.Fatal(err)
	}
	frame := got.(fields)
	if frame["sequence"] != uint32(8) || frame["timestampUs"] != "77" || !bytes.Equal(frame["jpeg"].([]byte), jpeg) {
		t.Fatal("wrong frame")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	board.Close()
	if _, err := call("lite-camera-frame", "{}"); err == nil {
		t.Fatal("disconnected camera returned another frame")
	}
}
