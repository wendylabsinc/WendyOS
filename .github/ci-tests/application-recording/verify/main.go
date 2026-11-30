// Independently decode the CLI's .wdr output using the framing in read_export.py.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"slices"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

func main() {
	if len(os.Args) != 5 {
		log.Fatal("expected export file, sender receipt, app and record ID")
	}
	if err := verify(os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err != nil {
		log.Fatal(err)
	}
}

func verify(path, receiptPath, app, id string) error {
	var receipt struct {
		App, Id  string
		Envelope []byte
	}
	b, err := os.ReadFile(receiptPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &receipt); err != nil {
		return err
	}
	var sent pb.Record
	if err := proto.Unmarshal(receipt.Envelope, &sent); err != nil {
		return err
	}
	if receipt.App != app || receipt.Id != id || sent.Id != id {
		return fmt.Errorf("sender identity mismatch")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var header [2]uint32
	if err := binary.Read(f, binary.BigEndian, &header); err != nil {
		return err
	}
	if header[0] == 0 || header[0] > (1<<20)+(64<<10) {
		return fmt.Errorf("invalid frame length")
	}
	body := make([]byte, header[0])
	if _, err := io.ReadFull(f, body); err != nil {
		return err
	}
	if crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli)) != header[1] {
		return fmt.Errorf("frame CRC32C mismatch")
	}
	if n, err := f.Read(make([]byte, 1)); err != io.EOF || n != 0 {
		return fmt.Errorf("unexpected trailing frame or bytes")
	}
	var stored pb.StoredRecord
	if err := proto.Unmarshal(body, &stored); err != nil {
		return err
	}
	if stored.AppId != app || stored.Service != "" || stored.Stream != "samples" || !proto.Equal(stored.Record, &sent) {
		return fmt.Errorf("export identity, timing or record bytes differ from sent envelope")
	}
	desc := stored.GetStreamDescriptor()
	if desc.GetMediaType() != "application/protobuf" || desc.GetSchema() != "wendy.agent.apps.v1.TimeSeriesBatch" ||
		desc.GetClock() != "CLOCK_BOOTTIME" || len(desc.GetChannels()) != 1 {
		return fmt.Errorf("wrong stream descriptor")
	}
	channel := desc.Channels[0]
	if channel.Name != "temperature" || channel.Unit != "Cel" || channel.Type != "float64" {
		return fmt.Errorf("wrong channel")
	}
	var batch pb.TimeSeriesBatch
	if err := proto.Unmarshal(stored.Record.Payload, &batch); err != nil {
		return err
	}
	t := batch.GetTiming()
	if !proto.Equal(t, sent.Timing) || t.GetCount() != 3 || t.GetClock() != "CLOCK_BOOTTIME" ||
		t.GetStartNanos() <= 0 || t.GetStartNanos() != sent.GetClientBoottimeNanos() || t.GetPeriodNanos() != 1_000_000 ||
		len(t.GetTimestampsNanos()) != 0 || t.GetBootId() == "" || t.GetBootId() != sent.BootId ||
		stored.ReceiptBootId != sent.BootId || stored.ReceiptBoottimeNanos < t.GetStartNanos()+2_000_000 || stored.ReceiptUnixNanos <= 0 {
		return fmt.Errorf("capture timing or receipt mismatch")
	}
	if len(batch.Columns) != 1 || !slices.Equal(batch.Columns[0].GetFloat64Values().GetValues(), []float64{21.5, 21.6, 21.4}) ||
		!bytes.Equal(stored.Record.Payload, sent.Payload) {
		return fmt.Errorf("wrong sample payload")
	}
	fmt.Printf("Verified one CRC32C frame for %s/samples %s, three samples starting at %d, Agent receipt %d\n", app, id, t.GetStartNanos(), stored.ReceiptBoottimeNanos)
	return nil
}
