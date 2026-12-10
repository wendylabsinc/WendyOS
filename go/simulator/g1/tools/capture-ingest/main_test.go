package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

func fixture(t *testing.T, stamps []int64) string {
	t.Helper()
	dir := t.TempDir()
	run := "00112233445566778899aabbccddeeff"
	geometry := json.RawMessage(`{"frame":"simulation_world","geoms":[]}`)
	h := sha256.Sum256(geometry)
	mapID := hex.EncodeToString(h[:])
	var content bytes.Buffer
	for i := 0; i <= len(stamps); i++ {
		r := row{Schema: schema, RunID: run, Sequence: i, Kind: "geometry"}
		r.Payload.MapSHA256 = mapID
		if i == 0 {
			r.Payload.Geometry = geometry
		} else {
			r.Kind = "sample"
			r.SimulationNS = stamps[i-1]
		}
		encoded, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		content.Write(encoded)
		content.WriteByte('\n')
	}
	h = sha256.Sum256(content.Bytes())
	m := manifest{Schema: schema, RunID: run, Complete: true, Frames: len(stamps), Records: len(stamps) + 1,
		Bytes: content.Len(), SHA256: hex.EncodeToString(h[:])}
	meta, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), meta, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "records.jsonl"), content.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDurableCaptureRoundtripRestartAndDedup(t *testing.T) {
	records, err := load(fixture(t, []int64{0, 100000000, 200000000}))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	cfg := appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: schema}
	for pass := 0; pass < 2; pass++ {
		m, err := data.NewManager(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			duplicate, err := m.RecordStream(appID, "", stream, cfg, r)
			if err != nil || duplicate != (pass == 1) {
				t.Fatalf("pass %d: duplicate=%v err=%v", pass, duplicate, err)
			}
		}
		var exported bytes.Buffer
		if err := m.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error { return data.WriteRecording(&exported, r) }); err != nil {
			t.Fatal(err)
		}
		for _, expected := range records {
			stored, _, err := data.ReadRecording(&exported)
			if err != nil || !proto.Equal(expected, stored.GetRecord()) {
				t.Fatalf("export changed bytes/timing: %v", err)
			}
			if stored.Record.ClientBoottimeNanos != nil {
				t.Fatal("fabricated imported acquisition time")
			}
		}
		if exported.Len() != 0 {
			t.Fatal("unexpected duplicate records")
		}
	}
}

func TestRejectDamagedCaptureAndTimeReversal(t *testing.T) {
	dir := fixture(t, []int64{100, 99})
	if _, err := load(dir); err == nil {
		t.Fatal("accepted time reversal")
	}
	dir = fixture(t, []int64{0})
	f, err := os.OpenFile(filepath.Join(dir, "records.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("extra\n")
	f.Close()
	if _, err := load(dir); err == nil {
		t.Fatal("accepted corrupt capture")
	}
	dir = fixture(t, []int64{0})
	os.Remove(filepath.Join(dir, "manifest.json"))
	if _, err := load(dir); err == nil {
		t.Fatal("accepted interrupted capture")
	}
}
