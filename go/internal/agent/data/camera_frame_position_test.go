package data

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

func TestCameraFramePositionPersistsWithItsExactInput(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: recording.CameraFramePositionSchema}
	ep, err := m.Start(StartOptions{Sources: []string{"applications"}})
	if err != nil {
		t.Fatal(err)
	}
	position := recording.CameraFramePosition{
		RoomID: "0590a9ef-135c-4c7e-813a-b397b26fc4a5", ModelRevision: "e7724260-a91b-4a2d-b2de-62bb9a18107d",
		SourceID: "v4l2:/dev/video9", SampleID: 19, AgentCaptureRealtimeNanos: 1750000000123456789,
		PositionMeters: recording.PositionMeters{X: 0, Y: 2, Z: -1}, UncertaintyMeters: proto.Float64(0.35),
	}
	record, err := position.Record()
	if err != nil {
		t.Fatal(err)
	}
	for _, duplicate := range []bool{false, true} {
		got, err := m.RecordStream("test.app", "", "positions", cfg, record)
		if got != duplicate || err != nil {
			t.Fatalf("record: duplicate=%v, error=%v", got, err)
		}
	}
	if _, err := m.Stop(AdHocEpisodeKey); err != nil {
		t.Fatal(err)
	}
	assertSample := func(stored *pb.StoredRecord) {
		t.Helper()
		got, err := recording.DecodeCameraFramePosition(stored.GetRecord())
		if err != nil || stored.GetStreamDescriptor().GetSchema() != cfg.Schema || got.PositionMeters != position.PositionMeters ||
			got.UncertaintyMeters == nil || *got.UncertaintyMeters != 0.35 ||
			!got.MatchesFrame(position.SourceID, 19, position.AgentCaptureRealtimeNanos, "", 0) ||
			got.MatchesFrame(position.SourceID, 19, position.AgentCaptureRealtimeNanos+1, "", 0) ||
			got.MatchesFrame(position.SourceID, 20, position.AgentCaptureRealtimeNanos, "", 0) {
			t.Fatalf("stored position: %+v, %v", got, err)
		}
	}
	f, err := os.Open(filepath.Join(m.root, ep.ID, RecordingLogFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stored, _, err := ReadRecording(f)
	if err != nil {
		t.Fatal(err)
	}
	assertSample(stored)
	if _, _, err = ReadRecording(f); !errors.Is(err, io.EOF) {
		t.Fatalf("expected one record: %v", err)
	}
	m, err = NewManager(m.root)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	if err := m.ExportRecording("test.app", "", "positions", func(r *pb.StoredRecord) error {
		count++
		assertSample(r)
		return nil
	}); err != nil || count != 1 {
		t.Fatalf("export: count=%d, error=%v", count, err)
	}

	for _, edit := range []func(*pb.Record){
		func(r *pb.Record) { r.Inputs = nil },
		func(r *pb.Record) { r.Inputs[0].SampleId++ },
		func(r *pb.Record) { r.Inputs[0].SourceId = "other" },
		func(r *pb.Record) { r.Payload = []byte(strings.Replace(string(r.Payload), `"y":2,`, "", 1)) },
		func(r *pb.Record) { r.Payload = []byte(strings.Replace(string(r.Payload), `"z":-1`, `"z":null`, 1)) },
		func(r *pb.Record) {
			r.Payload = []byte(strings.Replace(string(r.Payload), position.RoomID, "no-room", 1))
		},
		func(r *pb.Record) {
			r.Payload = []byte(strings.Replace(string(r.Payload), position.ModelRevision, "", 1))
		},
		func(r *pb.Record) { r.Payload = []byte(strings.Replace(string(r.Payload), "0.35", "-0.1", 1)) },
	} {
		bad := proto.Clone(record).(*pb.Record)
		edit(bad)
		if err := validateStreamRecord(cfg, bad); err == nil {
			t.Fatalf("accepted invalid position %s", bad)
		}
	}
}

func TestCameraFramePositionMatchesNativeGo2Timestamps(t *testing.T) {
	p := recording.CameraFramePosition{
		SourceID: "unitree:GO2:front", AgentCaptureRealtimeNanos: 1750000000123456789, NativeTimestampNanos: proto.Int64(0),
		RoomID: "0590a9ef-135c-4c7e-813a-b397b26fc4a5", ModelRevision: "e7724260-a91b-4a2d-b2de-62bb9a18107d",
	}
	r, err := p.Record()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Inputs) != 0 {
		t.Fatal("camera supplied an unknown sample ID")
	}
	got, err := recording.DecodeCameraFramePosition(r)
	if err != nil || !got.MatchesFrame(p.SourceID, 51, p.AgentCaptureRealtimeNanos, recording.UnitreeVideoClock, 0) {
		t.Fatalf("missing frame: %+v, %v", got, err)
	}
	if got.MatchesFrame(p.SourceID, 51, p.AgentCaptureRealtimeNanos, "CLOCK_BOOTTIME", 0) ||
		got.MatchesFrame(p.SourceID, 51, p.AgentCaptureRealtimeNanos+1, recording.UnitreeVideoClock, 0) ||
		got.MatchesFrame(p.SourceID, 51, p.AgentCaptureRealtimeNanos, recording.UnitreeVideoClock, 100000) {
		t.Fatal("matched a different frame")
	}
	r.Inputs = []*pb.SampleRef{{SourceId: p.SourceID, SampleId: 51}}
	if _, err := recording.DecodeCameraFramePosition(r); err == nil {
		t.Fatal("accepted conflicting envelope")
	}
	p.SourceID = "v4l2:/dev/video9"
	if _, err := p.Record(); err == nil {
		t.Fatal("accepted native fallback for a different clock")
	}
}
