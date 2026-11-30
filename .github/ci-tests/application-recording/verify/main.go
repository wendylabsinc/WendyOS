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
	"path/filepath"
	"slices"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

func main() {
	if len(os.Args) == 5 && os.Args[1] == "episode" {
		if err := verifyEpisode(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) != 5 {
		log.Fatal("expected export file, sender receipt, app and record ID")
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	var stored pb.StoredRecord
	if err := verifyFrame(f, &stored, os.Args[2], os.Args[3], os.Args[4]); err != nil {
		log.Fatal(err)
	}
	if err := requireEnd(f); err != nil {
		log.Fatal(err)
	}
}

func requireEnd(f io.Reader) error {
	if n, err := f.Read(make([]byte, 1)); err != io.EOF || n != 0 {
		return fmt.Errorf("unexpected trailing frame or bytes")
	}
	return nil
}

func verifyFrame(f io.Reader, stored *pb.StoredRecord, receiptPath, app, id string) error {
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
	if err := proto.Unmarshal(body, stored); err != nil {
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

// Match each checksummed frame to the sealed episode clock.
func verifyEpisode(work, app, buffer string) error {
	window, err := time.ParseDuration(buffer)
	if err != nil || window <= 0 {
		return fmt.Errorf("invalid campaign buffer %q", buffer)
	}
	var manifest struct {
		Boot        string `json:"boot_id"`
		Clock       string `json:"canonical_clock"`
		Origin      int64  `json:"request_boottime_nanos"`
		CaptureStop int64  `json:"capture_stopped_episode_nanos"`
		Stop        int64  `json:"stopped_episode_nanos"`
		ModelIO     struct {
			Log string `json:"binary_outcome_log"`
		} `json:"model_io"`
		Sources []struct {
			Source struct {
				ID string `json:"id"`
			} `json:"source"`
			Count     int   `json:"count"`
			Actual    int64 `json:"actual_offset_nanos"`
			Requested int64 `json:"requested_offset_nanos"`
		} `json:"sources"`
	}
	dir := filepath.Join(work, "complete")
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		return err
	}
	if manifest.ModelIO.Log != "records.wdr" || manifest.Clock != "CLOCK_BOOTTIME" || manifest.Boot == "" ||
		manifest.Origin <= 0 || manifest.CaptureStop <= 0 || manifest.Stop <= manifest.CaptureStop {
		return fmt.Errorf("invalid outcome log or episode clock boundaries")
	}
	f, err := os.Open(filepath.Join(dir, manifest.ModelIO.Log))
	if err != nil {
		return err
	}
	defer f.Close()
	for _, phase := range []string{"first", "newest"} {
		var frame pb.StoredRecord
		if err := verifyFrame(f, &frame, filepath.Join(work, phase+".json"), app, app+"-"+phase); err != nil {
			return err
		}
		arrival := frame.ReceiptBoottimeNanos - manifest.Origin
		if !frame.ClientTimestampAccepted || frame.ReceiptBootId != manifest.Boot ||
			frame.EpisodeNanos != frame.Record.GetClientBoottimeNanos()-manifest.Origin {
			return fmt.Errorf("%s: record is not aligned to the episode boot clock", phase)
		}
		switch phase {
		case "first":
			if !frame.Preroll || frame.EpisodeNanos >= 0 || arrival >= 0 {
				return fmt.Errorf("first record is not pre-trigger")
			}
			matched := 0
			for _, source := range manifest.Sources {
				if source.Source.ID != "applications" {
					continue
				}
				matched++
				if source.Count != 2 || source.Actual != frame.EpisodeNanos || source.Requested != -window.Nanoseconds() ||
					frame.EpisodeNanos < source.Requested {
					return fmt.Errorf("wrong application count or pre-roll offset")
				}
			}
			if matched != 1 {
				return fmt.Errorf("expected one applications source")
			}
		case "newest":
			if frame.Preroll || frame.EpisodeNanos <= manifest.CaptureStop || arrival >= manifest.Stop {
				return fmt.Errorf("newest record did not arrive within the post-capture drain")
			}
		}
		fmt.Printf("%s episode_nanos=%d arrival_nanos=%d capture_stop=%d sealed=%d\n", phase, frame.EpisodeNanos, arrival, manifest.CaptureStop, manifest.Stop)
	}
	return requireEnd(f)
}
