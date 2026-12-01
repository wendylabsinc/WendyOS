package services

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	thermaldata "github.com/wendylabsinc/wendy/go/internal/agent/data/thermal"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
)

func TestThermalDataExactStoredSamplesAndExportDescriptor(t *testing.T) {
	svc, fake := newUSBThermalTestService(t)
	session := data.CaptureSession{Directory: t.TempDir(), RequestBootNanos: 1}
	source := data.Source{ID: usbThermalHubKeyPrefix + testThermalStableID, Kind: "camera"}
	first := testRawFrame(0x4b)
	first.Sequence = 65535
	// Different picture and temperature values expose accidental picture decode.
	for i := 0; i < 256*192*2; i++ {
		first.Data[i] = 0x20
	}
	binary.LittleEndian.PutUint16(first.Data[256*192*2:], 20000)
	second := testRawFrame(0x4b)
	second.Sequence = 0
	second.Timestamp = first.Timestamp.Add(time.Second)
	result := make(chan *thermalDataCapture, 1)
	failures := make(chan error, 1)
	go func() {
		c, err := svc.startThermalDataCapture(context.Background(), session, source, testThermalStableID)
		if err != nil {
			failures <- err
			return
		}
		result <- c
	}()
	eventually(t, "raw measurement subscriber", func() bool { return fake.subscriptions() == 1 })
	select {
	case <-result:
		t.Fatal("recording reported ready before first measurement")
	default:
	}
	fake.feed <- first
	var capture *thermalDataCapture
	select {
	case capture = <-result:
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(spWait):
		t.Fatal("first measurement not ready")
	}
	fake.feed <- second
	dir := filepath.Join(session.Directory, "cameras", safeCaptureName(source.ID))
	eventually(t, "two exact stored samples", func() bool {
		info, err := os.Stat(filepath.Join(dir, "thermal.raw"))
		return err == nil && info.Size() == int64(len(first.Data)+len(second.Data))
	})
	note, err := capture.stop()
	if err != nil {
		t.Fatal(err)
	}
	if capture.count != 2 || capture.discontinuities != 0 || !strings.Contains(note, "no thermal pre-roll") {
		t.Fatalf("%s", note)
	}
	payload, err := os.ReadFile(filepath.Join(dir, "thermal.raw"))
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), first.Data...), second.Data...)
	if !bytes.Equal(payload, want) {
		t.Fatal("measurement bytes changed")
	}
	rawIndex, err := os.ReadFile(filepath.Join(dir, "thermal-index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(rawIndex))
	for i, wantFrame := range []usbthermal.RawFrame{first, second} {
		var record thermalDataIndex
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record.ByteOffset != int64(i*len(first.Data)) || record.ByteLength != len(first.Data) || record.Sequence != wantFrame.Sequence || record.ReceiptRealtimeNanos != wantFrame.Timestamp.UnixNano() || record.RecorderBootNanos <= 0 || record.SequenceDiscontinuity {
			t.Fatalf("bad receipt/index: %+v", record)
		}
		stored := payload[record.ByteOffset : record.ByteOffset+int64(record.ByteLength)]
		decoded, err := thermaldata.Decode(stored, record.Layout)
		if err != nil {
			t.Fatal(err)
		}
		expected := uint16(0x4b4b)
		if i == 0 {
			expected = 20000
		}
		if decoded.Width != 256 || decoded.Height != 192 || decoded.Pixels[0] != expected {
			t.Fatalf("decoded picture as measurements: %+v", decoded.Hottest)
		}
	}
	description, err := os.ReadFile(filepath.Join(dir, "thermal.json"))
	if err != nil {
		t.Fatal(err)
	}
	var descriptor thermalDataDescriptor
	if err := json.Unmarshal(description, &descriptor); err != nil {
		t.Fatal(err)
	}
	if descriptor.MeasurementPreRollSupported || descriptor.EncodedFrameAlignment || descriptor.Delivery != "exact_stored_samples_bounded_best_effort" || descriptor.Layout.GetThermalPlane() == nil {
		t.Fatalf("dishonest thermal capabilities: %+v", descriptor)
	}
}

func TestThermalDataRatePolicyAndSequenceDiscontinuity(t *testing.T) {
	dir := t.TempDir()
	payload, err := os.Create(filepath.Join(dir, "thermal.raw"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.Create(filepath.Join(dir, "thermal-index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	capture := &thermalDataCapture{cancel: cancel, done: make(chan struct{}), ready: make(chan error, 1)}
	frames := make(chan usbthermal.RawFrame, 3)
	for _, seq := range []uint16{1, 2, 4} {
		f := testRawFrame(0x4b)
		f.Sequence = seq
		frames <- f
	}
	close(frames)
	source := data.Source{ID: "usbthermal:test", Capture: &data.SourceCapture{Rate: 0.01}}
	go capture.run(ctx, data.CaptureSession{}, source, usbThermalRawFormat(usbthermal.Layout{Width: 256, Height: 192}), frames, payload, index)
	<-capture.done
	note, err := capture.stop()
	if err == nil || !strings.Contains(err.Error(), "subscription ended") || capture.count != 1 || capture.skipped != 2 || capture.discontinuities != 1 {
		t.Fatalf("%s, err=%v", note, err)
	}
}

func TestThermalDataFaultReleasesUSBWithoutEpisodeStop(t *testing.T) {
	svc, fake := newUSBThermalTestService(t)
	session := data.CaptureSession{Directory: t.TempDir()}
	source := data.Source{ID: usbThermalHubKeyPrefix + testThermalStableID}
	result := make(chan *thermalDataCapture, 1)
	errors := make(chan error, 1)
	go func() {
		c, err := svc.startThermalDataCapture(context.Background(), session, source, testThermalStableID)
		if err != nil {
			errors <- err
			return
		}
		result <- c
	}()
	eventually(t, "raw subscriber", func() bool { return fake.subscriptions() == 1 })
	fake.feed <- testRawFrame(0x4b)
	var capture *thermalDataCapture
	select {
	case capture = <-result:
	case err := <-errors:
		t.Fatal(err)
	case <-time.After(spWait):
		t.Fatal("not ready")
	}
	invalid := testRawFrame(0x4b)
	invalid.Height--
	fake.feed <- invalid
	select {
	case <-capture.done:
	case <-time.After(spWait):
		t.Fatal("capture did not fail")
	}
	eventually(t, "fault released subscription before Stop", func() bool { return fake.subscriptions() == 0 })
	_, err := capture.stop()
	if err == nil || !strings.Contains(err.Error(), "layout changed") {
		t.Fatalf("err=%v", err)
	}
}
