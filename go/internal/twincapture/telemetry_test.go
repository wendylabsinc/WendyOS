package twincapture

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

const twinAppID = "dev.wendy.digital-twin"

var telemetryStream = appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: "wendy.go2.topic-chunk.v1"}

func TestIdenticalUndatedReadingsRetainDistinctIdentities(t *testing.T) {
	p := topicPacket{"GO2TEST1", &pb.UnitreeTopicMessage{Topic: "rt/lowstate", Data: []byte("still")}}
	first, err := p.id()
	if err != nil {
		t.Fatal(err)
	}
	next, err := p.id()
	if err != nil || next == first {
		t.Fatalf("undated packet IDs %q, %q, error %v", first, next, err)
	}
}

func TestLargeTopicReassembledFromWendyData(t *testing.T) {
	m, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := topicPacket{"GO2TEST1", &pb.UnitreeTopicMessage{Topic: "rt/utlidar/voxel_map_compressed", ReceivedUnixNanos: 1750000000123456789, Binary: true, Data: bytes.Repeat([]byte{0, 255, 1}, 500000)}}
	id, err := p.id()
	if err != nil {
		t.Fatal(err)
	}
	for _, duplicate := range []bool{false, true} {
		err = p.write(id, func(r *recordingpb.Record) error {
			if proto.Size(r) > 160<<10 {
				t.Fatalf("packet exceeds safe Unix socket size: %d", proto.Size(r))
			}
			found, err := m.RecordStream(twinAppID, "", "go2-telemetry", telemetryStream, r)
			if found != duplicate {
				t.Errorf("duplicate %v, want %v", found, duplicate)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var raw []byte
	err = m.ExportRecording(twinAppID, "", "go2-telemetry", func(record *recordingpb.StoredRecord) error {
		var c topicChunk
		if err := json.Unmarshal(record.Record.Payload, &c); err != nil {
			return err
		}
		if c.PacketID != id || c.Total != len(p.msg.Data) || c.Offset != len(raw) || c.ReceivedUnixNanos != p.msg.ReceivedUnixNanos || c.Binary != p.msg.Binary || c.Topic != p.msg.Topic || c.Serial != p.serial {
			t.Fatal("incorrect packet metadata", c.Offset, c.Total, c.PacketID)
		}
		raw = append(raw, c.Data...)
		return nil
	})
	if err != nil || !bytes.Equal(raw, p.msg.Data) {
		t.Fatalf("invalid reconstructed packet: %v, %d bytes", err, len(raw))
	}
}

// Exercise the actual SOCK_SEQPACKET producer and the agent's durable journal,
// including a committed packet whose socket closed before it was acknowledged.
func TestTopicSocketRetriesCommittedPacket(t *testing.T) {
	msg := &pb.UnitreeTopicMessage{Topic: "rt/lowstate", ReceivedUnixNanos: 12, Data: []byte("raw")}
	testSocketRetry(t, "go2-telemetry", telemetryStream, func(rec *Recorder) {
		rec.Topic("GO2TEST1", msg)
	})
}

func TestCameraFramePositionSocketRetriesCommittedEstimate(t *testing.T) {
	position := recording.CameraFramePosition{
		RoomID: "0590a9ef-135c-4c7e-813a-b397b26fc4a5", ModelRevision: "e7724260-a91b-4a2d-b2de-62bb9a18107d",
		SourceID: "unitree:GO2TEST1:front", AgentCaptureRealtimeNanos: 12, NativeTimestampNanos: proto.Int64(0),
		PositionMeters: recording.PositionMeters{X: 2, Y: 0.4, Z: -1}, Estimator: "test",
	}
	cfg := appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: recording.CameraFramePositionSchema}
	testSocketRetry(t, "camera-frame-positions", cfg, func(rec *Recorder) {
		rec.CameraFramePosition(position)
	})
}

func testSocketRetry(t *testing.T, stream string, cfg appconfig.RecordingStream, publish func(*Recorder)) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("WendyOS recording uses Linux SOCK_SEQPACKET")
	}
	m, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	streamDir, err := os.MkdirTemp("/tmp", "wd-topic-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(streamDir) })
	socket := filepath.Join(streamDir, stream+".sock")
	l, err := net.Listen("unixpacket", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		for _, duplicate := range []bool{false, true} {
			c, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			b := make([]byte, 160<<10)
			n, err := c.Read(b)
			var r recordingpb.Record
			if err == nil {
				err = proto.Unmarshal(b[:n], &r)
			}
			if err == nil {
				var found bool
				found, err = m.RecordStream(twinAppID, "", stream, cfg, &r)
				if err == nil && found != duplicate {
					err = errors.New("retry did not use identical content and ID")
				}
			}
			if err == nil && duplicate {
				ack, _ := proto.Marshal(&recordingpb.Ack{Id: r.Id, State: recordingpb.Ack_DUPLICATE})
				_, err = c.Write(ack)
			}
			c.Close()
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	dir := t.TempDir()
	rec := New(dir, streamDir)
	publish(rec)
	publish(rec)
	rec.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("recorder never retried the packet")
	}
	segments, err := rec.segments()
	if err != nil || len(segments) != 0 {
		t.Fatal("Wendy Data record appeared in private capture", segments, err)
	}
}
