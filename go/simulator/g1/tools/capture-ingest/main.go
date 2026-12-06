// capture-ingest verifies a simulator spool before committing it to Wendy Data.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

const schema = "wendy.sim-localization.v1"
const appID = "sh.wendy.simulator.localization"
const stream = "samples"
const maxPacket = 128 * 1024

type manifest struct {
	Schema   string `json:"schema"`
	RunID    string `json:"run_id"`
	Complete bool   `json:"complete"`
	Frames   int    `json:"frames"`
	Records  int    `json:"records"`
	Bytes    int    `json:"bytes"`
	SHA256   string `json:"sha256"`
}

type row struct {
	Schema       string `json:"schema"`
	RunID        string `json:"run_id"`
	Sequence     int    `json:"sequence"`
	Kind         string `json:"kind"`
	Epoch        uint64 `json:"epoch"`
	SimulationNS int64  `json:"simulation_ns"`
	Payload      struct {
		MapSHA256 string          `json:"map_sha256"`
		Geometry  json.RawMessage `json:"geometry"`
	} `json:"payload"`
}

// Read and validate everything before any durable mutation. Keep the bounded
// validated bytes in memory, so a changed source cannot race the import.
func load(dir string) ([]*pb.Record, error) {
	meta, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if err = json.Unmarshal(meta, &m); err != nil {
		return nil, err
	}
	if m.Schema != schema || !m.Complete || m.Frames < 1 || m.Records < m.Frames || m.Bytes > 64<<20 || m.Bytes < 1 {
		return nil, errors.New("capture is incomplete, empty, unsupported or exceeds 64 MiB")
	}
	id, err := hex.DecodeString(m.RunID)
	if err != nil || len(id) != 16 {
		return nil, errors.New("invalid run identity")
	}
	f, err := os.Open(filepath.Join(dir, "records.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	encoded, err := io.ReadAll(io.LimitReader(f, int64(m.Bytes)+1))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encoded)
	if len(encoded) != m.Bytes || hex.EncodeToString(digest[:]) != m.SHA256 || encoded[len(encoded)-1] != '\n' {
		return nil, errors.New("capture checksum/length mismatch")
	}
	scanner := bufio.NewScanner(bytes.NewReader(encoded))
	scanner.Buffer(make([]byte, maxPacket), maxPacket)
	var records []*pb.Record
	maps := map[string]bool{}
	last := map[uint64]int64{}
	frames := 0
	for scanner.Scan() {
		payload := bytes.Clone(scanner.Bytes())
		var r row
		if err := json.Unmarshal(payload, &r); err != nil {
			return nil, err
		}
		if r.Schema != schema || r.RunID != m.RunID || r.Sequence != len(records) || r.SimulationNS < 0 {
			return nil, errors.New("invalid sample identity, sequence or timestamp")
		}
		switch r.Kind {
		case "geometry":
			h := sha256.Sum256(r.Payload.Geometry)
			if hex.EncodeToString(h[:]) != r.Payload.MapSHA256 {
				return nil, errors.New("geometry checksum mismatch")
			}
			maps[r.Payload.MapSHA256] = true
		case "sample":
			if !maps[r.Payload.MapSHA256] {
				return nil, errors.New("sample references missing geometry")
			}
			if stamp, ok := last[r.Epoch]; ok && r.SimulationNS < stamp {
				return nil, errors.New("time reversed within simulation epoch")
			}
			last[r.Epoch] = r.SimulationNS
			frames++
		default:
			return nil, errors.New("unsupported record kind")
		}
		records = append(records, &pb.Record{
			Id: fmt.Sprintf("%s/%d", r.RunID, r.Sequence), Payload: payload,
			// Imported data must not acquire a fabricated local boot timestamp.
			Timing: &pb.SampleTiming{Clock: fmt.Sprintf("MUJOCO_SIMULATION/%s/%d", r.RunID, r.Epoch),
				Count: 1, TimestampsNanos: []int64{r.SimulationNS}},
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(records) != m.Records || frames != m.Frames {
		return nil, errors.New("capture record/frame count mismatch")
	}
	return records, nil
}

func send(path string, r *pb.Record) error {
	encoded, err := proto.Marshal(r)
	if err != nil {
		return err
	}
	// An uncertain outcome retries identical bytes and ID. Never retimestamp.
	for attempt := 0; attempt < 2; attempt++ {
		conn, e := net.DialTimeout("unixpacket", path, 5*time.Second)
		if e != nil {
			err = e
			continue
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		n, e := conn.Write(encoded)
		if e == nil && n != len(encoded) {
			e = io.ErrShortWrite
		}
		response := make([]byte, 4096)
		if e == nil {
			n, e = conn.Read(response)
		}
		conn.Close()
		if e != nil {
			err = e
			continue
		}
		ack := new(pb.Ack)
		if e = proto.Unmarshal(response[:n], ack); e != nil {
			return e
		}
		if ack.Id != r.Id {
			return errors.New("acknowledgement ID mismatch")
		}
		if ack.State != pb.Ack_COMMITTED && ack.State != pb.Ack_DUPLICATE {
			return fmt.Errorf("record rejected: %s", ack.Error)
		}
		return nil
	}
	return err
}

func run() error {
	input := flag.String("input", "", "finalized capture directory")
	store := flag.String("store", "", "local offline Wendy Data store for pipeline validation")
	socket := flag.String("socket", "", "entitled application's samples.sock on Linux")
	export := flag.String("export", "", "new .wdr export file; requires --store")
	flag.Parse()
	if *input == "" || (*store == "") == (*socket == "") || *export != "" && *store == "" {
		return errors.New("use --input DIR and exactly one of --store DIR or --socket PATH; optional --export FILE with store")
	}
	records, err := load(*input)
	if err != nil {
		return err
	}
	if *socket != "" {
		for _, r := range records {
			if err := send(*socket, r); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond) // Bounded below the per-app packet limit.
		}
		fmt.Printf("acknowledged %d records by Wendy Agent\n", len(records))
		return nil
	}
	m, err := data.NewManager(*store)
	if err != nil {
		return err
	}
	cfg := appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: schema}
	duplicates := 0
	for _, r := range records {
		duplicate, err := m.RecordStream(appID, "", stream, cfg, r)
		if err != nil {
			return err
		}
		if duplicate {
			duplicates++
		}
	}
	// Read back from the real journal, verifying every payload and sample clock.
	want := map[string]*pb.Record{}
	for _, r := range records {
		want[r.Id] = r
	}
	if err := m.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error {
		if original, ok := want[r.Record.Id]; ok {
			if !proto.Equal(original, r.Record) {
				return errors.New("journal readback differs")
			}
			delete(want, r.Record.Id)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(want) != 0 {
		return errors.New("journal readback missing records")
	}
	if *export != "" {
		f, err := os.OpenFile(*export, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		err = m.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error { return data.WriteRecording(f, r) })
		err = errors.Join(err, f.Sync(), f.Close())
		if err != nil {
			return err
		}
	}
	fmt.Printf("verified %d records through Wendy Data durable journal (%d duplicates)\n", len(records), duplicates)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
