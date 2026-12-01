//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"syscall/js"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

type graphService struct {
	v2.DataServiceClient
	record          *pb.StoredRecord
	ack, checkpoint bool
}
type graphExport struct {
	grpc.ServerStreamingClient[pb.StoredRecord]
	record *pb.StoredRecord
}

func (s *graphExport) Recv() (*pb.StoredRecord, error) {
	if s.record == nil {
		return nil, io.EOF
	}
	r := s.record
	s.record = nil
	return r, nil
}
func (*graphExport) Trailer() metadata.MD {
	return metadata.Pairs("wendy-recording-checkpoint", "known-checkpoint")
}
func (s *graphService) ExportRecording(_ context.Context, r *v2.DataRecordingExportRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.StoredRecord], error) {
	s.checkpoint = r.Checkpoint
	return &graphExport{record: s.record}, nil
}
func (s *graphService) AcknowledgeRecordingExport(_ context.Context, r *v2.DataRecordingExportAckRequest, _ ...grpc.CallOption) (*v2.DataRecordingExportAckResponse, error) {
	s.ack = r.Checkpoint == "known-checkpoint" && r.AppId == "app" && r.Service == "sensor" && r.Stream == "temp"
	return &v2.DataRecordingExportAckResponse{}, nil
}

func TestGraphExport(t *testing.T) {
	timing := &pb.SampleTiming{Clock: "CLOCK_BOOTTIME", BootId: "boot1", Count: 2, TimestampsNanos: []int64{1e9, 3e9}}
	batch := &pb.TimeSeriesBatch{Timing: timing, Columns: []*pb.SampleColumn{{Values: &pb.SampleColumn_Float64Values{Float64Values: &pb.Float64Values{Values: []float64{18.25, 21.5}}}}}}
	payload, err := proto.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	record := &pb.StoredRecord{AppId: "app", Service: "sensor", Stream: "temp", Record: &pb.Record{Id: "r1", Payload: payload}, StreamDescriptor: &pb.StreamDescriptor{Schema: "wendy.agent.apps.v1.TimeSeriesBatch", Channels: []*pb.Channel{{Name: "Temperature", Unit: "Cel"}}}}
	for _, tt := range []struct {
		method string
		fail   bool
	}{{"data-preview", false}, {"data-follow", true}, {"data-follow", false}} {
		s := &graphService{record: record}
		var saved []byte
		write := js.FuncOf(func(_ js.Value, args []js.Value) any {
			if s.ack {
				t.Error("acknowledged before writing")
			}
			if tt.fail {
				return js.Global().Get("Promise").Call("reject", js.Global().Get("Error").New("disk full"))
			}
			saved = make([]byte, args[0].Length())
			js.CopyBytesToGo(saved, args[0])
			return js.Global().Get("Promise").Call("resolve", "chunk.wdr")
		})
		js.Global().Set("wendyGraphArchive", js.ValueOf(map[string]any{"write": write}))
		result, err := graphRequest(context.Background(), &grpcclient.AgentConnection{DataService: s}, request{Method: tt.method, Params: []byte(`{"app":"app","service":"sensor","stream":"temp"}`)})
		write.Release()
		if s.checkpoint != (tt.method == "data-follow") || s.ack != (s.checkpoint && !tt.fail) {
			t.Fatalf("%s: checkpoint %t, acknowledged %t", tt.method, s.checkpoint, s.ack)
		}
		if tt.fail {
			if err == nil {
				t.Fatal("missing save error")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		g := result.(graphResult)
		if g.Records != 1 || len(g.Points) != 2 || g.Points[1].Time != 3 || g.Points[1].Values[0] != 21.5 || g.Clock != "CLOCK_BOOTTIME" || g.Boot != "boot1" || g.Channels[0] != "Temperature (Cel)" {
			t.Fatalf("unexpected plot: %+v", g)
		}
		if tt.method == "data-preview" {
			if len(saved) != 0 {
				t.Fatal("preview wrote to disk")
			}
			continue
		}
		if len(saved) < 8 || int(binary.BigEndian.Uint32(saved[:4])) != len(saved)-8 || binary.BigEndian.Uint32(saved[4:8]) != crc32.Checksum(saved[8:], crc32.MakeTable(crc32.Castagnoli)) {
			t.Fatal("invalid WDR")
		}
		var stored pb.StoredRecord
		if proto.Unmarshal(saved[8:], &stored) != nil || !proto.Equal(&stored, record) || !bytes.Equal(stored.Record.Payload, payload) {
			t.Fatal("archive changed the record")
		}
	}
}
