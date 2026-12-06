package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
)

func sample(sequence int, payload string) []byte {
	return []byte(fmt.Sprintf(`{"schema":"%s","run_id":"00112233445566778899aabbccddeeff","sequence":%d,"kind":"frame","host_monotonic_ns":900,"epoch":3,"simulation_ns":123456789,"payload":%s}`, schema, sequence, payload))
}

func testOptions(t *testing.T) options {
	t.Helper()
	return options{store: filepath.Join(t.TempDir(), "store"), maxBytes: 1 << 20}
}

func retained(t *testing.T, root string) []*pb.StoredRecord {
	t.Helper()
	manager, err := data.NewManager(root)
	if err != nil {
		t.Fatal(err)
	}
	var records []*pb.StoredRecord
	if err = manager.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error {
		records = append(records, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return records
}

func TestLiveCommitVisibleBeforeEOFAndOriginalTime(t *testing.T) {
	opts := testOptions(t)
	opts.export = filepath.Join(t.TempDir(), "exports")
	reader, writer := io.Pipe()
	outReader, outWriter := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	defer outReader.Close()
	defer outWriter.Close()
	done := make(chan error, 1)
	go func() { done <- run(reader, outWriter, io.Discard, opts) }()
	raw := sample(0, `{"acquisition_host":{"unix_ns":222},"image":"unaltered"}`)
	if _, err := writer.Write(append(bytes.Clone(raw), '\n')); err != nil {
		t.Fatal(err)
	}
	ackCh := make(chan acknowledgement, 1)
	go func() {
		var ack acknowledgement
		json.NewDecoder(outReader).Decode(&ack)
		ackCh <- ack
	}()
	select {
	case ack := <-ackCh:
		if ack.State != "COMMITTED" {
			t.Fatal(ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no live acknowledgement before EOF")
	}
	rows := retained(t, opts.store)
	if len(rows) != 1 || !bytes.Equal(rows[0].Record.Payload, raw) {
		t.Fatal("live payload missing or changed")
	}
	r := rows[0].Record
	if r.ClientBoottimeNanos != nil || r.BootId != "" || r.Timing.Clock != "MUJOCO_SIMULATION/00112233445566778899aabbccddeeff/3" || r.Timing.TimestampsNanos[0] != 123456789 {
		t.Fatal("acquisition clock changed", r)
	}
	select {
	case <-done:
		t.Fatal("recorder exited before EOF")
	default:
	}
	writer.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(opts.export, "sensors.wdr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	exported, _, err := data.ReadRecording(f)
	if err != nil || !bytes.Equal(exported.GetRecord().GetPayload(), raw) {
		t.Fatal("export readback mismatch", err)
	}
}

func TestRestartRetryDeduplicatesAndRejectsChangedContent(t *testing.T) {
	opts := testOptions(t)
	raw := sample(0, `{"pose":[1,2,3]}`)
	for i, expected := range []string{"COMMITTED", "DUPLICATE", "REJECTED"} {
		payload := raw
		if i == 2 {
			payload = sample(0, `{"pose":[1,2,4]}`)
		}
		var out bytes.Buffer
		if err := run(bytes.NewReader(append(bytes.Clone(payload), '\n')), &out, io.Discard, opts); err != nil {
			t.Fatal(err)
		}
		var ack acknowledgement
		if err := json.Unmarshal(out.Bytes(), &ack); err != nil || ack.State != expected {
			t.Fatal("unexpected acknowledgement", ack, err)
		}
	}
	if len(retained(t, opts.store)) != 1 {
		t.Fatal("retry created duplicate durable records")
	}
}

func TestQuotaRejectsWithoutOverwritingRetainedRecords(t *testing.T) {
	opts := testOptions(t)
	var input, output bytes.Buffer
	for i := 0; i < 20; i++ {
		input.Write(sample(i, `{"data":"`+strings.Repeat("x", 60000)+`"}`))
		input.WriteByte('\n')
	}
	if err := run(&input, &output, io.Discard, opts); err != nil {
		t.Fatal(err)
	}
	committed, rejected := 0, 0
	decoder := json.NewDecoder(&output)
	for i := 0; i < 20; i++ {
		var ack acknowledgement
		if err := decoder.Decode(&ack); err != nil {
			t.Fatal(err)
		}
		if ack.State == "COMMITTED" {
			committed++
		} else if ack.State == "REJECTED" {
			rejected++
		}
	}
	if committed == 0 || rejected == 0 || len(retained(t, opts.store)) != committed {
		t.Fatalf("quota accounting: %d committed, %d rejected", committed, rejected)
	}
}

func TestMalformedEnvelopeFailsBeforeStorage(t *testing.T) {
	for _, raw := range [][]byte{
		sample(0, `null`), sample(0, `[]`), []byte(strings.Repeat("x", maxPacket+1)),
		bytes.Replace(sample(0, `{}`), []byte(`"epoch":3`), []byte(`"epoch":-1`), 1),
		bytes.Replace(sample(0, `{}`), []byte(`"frame"`), []byte(`"motion"`), 1),
	} {
		if _, err := parseRecord(raw); err == nil {
			t.Fatal("accepted malformed envelope")
		}
	}
}
