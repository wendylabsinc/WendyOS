package perception

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type captureTimeline struct {
	entries []TimelineEntry
	fail    bool
}

func (c *captureTimeline) RecordTimeline(_ context.Context, e TimelineEntry) (RecordingReceipt, error) {
	c.entries = append(c.entries, e)
	if c.fail {
		return RecordingReceipt{}, errors.New("lost ack")
	}
	return RecordingReceipt{RecordID: fmt.Sprintf("%s-r%d", e.ID, e.Revision), State: "DUPLICATE"}, nil
}

func TestTimelineExportRetriesImmutableSnapshotAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	s, err := Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	ingest(t, s, observation("sensor", "temperature", 0, Number(20)))
	recorder := &captureTimeline{fail: true}
	if _, err := s.ExportTimeline(context.Background(), recorder, start); err == nil {
		t.Fatal("lost ack treated as committed")
	}
	ingest(t, s, observation("sensor", "temperature", 1, Number(22)))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	recorder.fail = false
	if wrote, err := s.ExportTimeline(context.Background(), recorder, start.Add(time.Second)); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	if !reflect.DeepEqual(recorder.entries[0], recorder.entries[1]) {
		t.Fatal("ambiguous retry changed bytes/identity")
	}
	if err := s.Tick(start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := s.ExportTimeline(context.Background(), recorder, start.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	last := recorder.entries[len(recorder.entries)-1]
	if !last.Closed || last.Revision <= recorder.entries[0].Revision || last.Changes != 1 {
		t.Fatalf("latest revision lost: %+v", last)
	}
	status, err := s.ExportStatus()
	if err != nil || status.Failures != 1 || status.Acknowledged != 2 || status.PendingID != "" {
		t.Fatalf("incorrect export receipt %+v %v", status, err)
	}
}

func TestTimelineExportLossIsReportedUnderQuota(t *testing.T) {
	s := openTest(t, DefaultLimits())
	config := DefaultMemoryConfig()
	config.MaxEntries = 10
	config.SegmentMS = 1000
	if err := s.ConfigureMemory(config); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		ingest(t, s, observation("sensor", "temperature", i, Number(20)))
	}
	status, err := s.ExportStatus()
	if err != nil || status.EvictedUnexported != 5 {
		t.Fatalf("lost unexported history hidden: %+v %v", status, err)
	}
}

func TestTimelineExportKeepsChannelsSeparateWhileSkippingAcknowledgedEntries(t *testing.T) {
	s := openTest(t, DefaultLimits())
	numeric := observation("sensor", "temperature", 0, Number(20))
	numeric.Unit = "Cel"
	numeric.Uncertain = true
	ingest(t, s, numeric)
	ingest(t, s, observation("sensor", "running", 0, Boolean(true)))
	ingest(t, s, observation("microphone", "transcript", 0, Text("first")))
	recorder := &captureTimeline{}
	for i := 0; i < 3; i++ {
		if wrote, err := s.ExportTimeline(context.Background(), recorder, start); err != nil || !wrote {
			t.Fatal(wrote, err)
		}
	}
	if wrote, err := s.ExportTimeline(context.Background(), recorder, start); err != nil || wrote {
		t.Fatal("scan did not wrap", wrote, err)
	}
	ingest(t, s, observation("microphone", "transcript", 1, Text("second")))
	want, err := s.TimelineEntry(recorder.entries[2].ID)
	if err != nil {
		t.Fatal(err)
	}
	if wrote, err := s.ExportTimeline(context.Background(), recorder, start.Add(time.Minute)); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	got := recorder.entries[3]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("export mixed fields from other channels: got %+v; want %+v", got, want)
	}
	for _, o := range append([]Observation{got.First, got.Last}, got.Examples...) {
		if err := o.Validate(); err != nil {
			t.Fatal("exported invalid observation", err)
		}
	}
}
