// cooperation-record persists simulator observations through the production Wendy Data journal.
package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
)

const schema = "wendy.cooperation.v1"
const appID = "sh.wendy.simulator.cooperation"
const stream = "sensors"
const maxPacket = 64 << 10

type row struct {
	Schema          string          `json:"schema"`
	RunID           string          `json:"run_id"`
	Sequence        *uint64         `json:"sequence"`
	Kind            string          `json:"kind"`
	Epoch           *uint64         `json:"epoch"`
	SimulationNS    *int64          `json:"simulation_ns"`
	Truth           bool            `json:"truth"`
	HostMonotonicNS *int64          `json:"host_monotonic_ns"`
	Payload         json.RawMessage `json:"payload"`
}

type acknowledgement struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type options struct {
	store, export       string
	maxBytes, retention int64
}

func parseRecord(raw []byte) (*pb.Record, error) {
	if len(raw) == 0 || len(raw) > maxPacket {
		return nil, errors.New("record must contain 1..64 KiB")
	}
	var r row
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("record must be one JSON object")
	}
	id, err := hex.DecodeString(r.RunID)
	if err != nil || len(id) != 16 || len(r.RunID) != 32 || r.Schema != schema || r.Sequence == nil || r.Epoch == nil || r.SimulationNS == nil || *r.SimulationNS < 0 {
		return nil, errors.New("invalid record schema, identity or acquisition timestamp")
	}
	if r.HostMonotonicNS == nil || *r.HostMonotonicNS < 0 || (r.Kind != "frame" && r.Kind != "lidar" && r.Kind != "pose" && r.Kind != "target" && r.Kind != "task" && r.Kind != "truth" && r.Kind != "blob" && r.Kind != "manifest") {
		return nil, errors.New("unsupported kind or missing host clock")
	}
	if r.Kind == "truth" && !r.Truth {
		return nil, errors.New("evaluation truth requires truth stream")
	}
	payload := bytes.TrimSpace(r.Payload)
	if len(payload) < 2 || payload[0] != '{' {
		return nil, errors.New("cooperation payload must be an object")
	}
	return &pb.Record{
		Id: fmt.Sprintf("%s/%d", r.RunID, *r.Sequence), Payload: bytes.Clone(raw),
		// Preserve simulation acquisition time. The agent records its own
		// receipt clock; a simulator timestamp is never a Linux boot clock.
		Timing: &pb.SampleTiming{Clock: fmt.Sprintf("MUJOCO_SIMULATION/%s/%d", r.RunID, *r.Epoch),
			Count: 1, TimestampsNanos: []int64{*r.SimulationNS}},
	}, nil
}

func exportRecords(manager *data.Manager, path, stream string) (retErr error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	if err = manager.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error {
		return data.WriteRecording(f, r)
	}); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func run(input io.Reader, output, diagnostic io.Writer, opts options) error {
	if opts.store == "" {
		return errors.New("--store is required for this local simulator recorder")
	}
	cfg := appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: schema,
		Storage: &appconfig.RecordingStorage{MaxBytes: opts.maxBytes, RetentionSeconds: &opts.retention}}
	if err := appconfig.ValidateRecordingStreams(map[string]appconfig.RecordingStream{stream: cfg}); err != nil {
		return err
	}
	var manager *data.Manager
	var err error
	if opts.store != "" {
		manager, err = data.NewManager(opts.store)
		if err != nil {
			return err
		}
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), maxPacket+2)
	encoder := json.NewEncoder(output)
	committed, duplicates, rejected := 0, 0, 0
	for scanner.Scan() {
		record, err := parseRecord(scanner.Bytes())
		ack := acknowledgement{State: "REJECTED"}
		if err == nil {
			ack.ID = record.Id
			if manager != nil {
				var duplicate bool
				var envelope row
				_ = json.Unmarshal(record.Payload, &envelope)
				streamName := stream
				if envelope.Truth {
					streamName = "truth"
				}
				duplicate, err = manager.RecordStream(appID, "", streamName, cfg, record)
				if err == nil {
					ack.State = "COMMITTED"
					if duplicate {
						ack.State = "DUPLICATE"
					}
				}
			}
		}
		if err != nil {
			ack.Error = err.Error()
		}
		switch ack.State {
		case "COMMITTED":
			committed++
		case "DUPLICATE":
			duplicates++
		case "REJECTED":
			rejected++
		}
		if err := encoder.Encode(ack); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if opts.export != "" {
		if err := os.MkdirAll(opts.export, 0700); err != nil {
			return err
		}
		for _, name := range []string{"sensors", "truth"} {
			if err := exportRecords(manager, filepath.Join(opts.export, name+".wdr"), name); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(diagnostic, "cooperation recorder: %d committed, %d duplicates, %d rejected\n", committed, duplicates, rejected)
	return nil
}

func main() {
	var opts options
	verify := flag.String("verify-dir", "", "verify exported protobuf frames, CRC32C, clock and blob references")
	flag.StringVar(&opts.store, "store", "", "local Wendy Data store for host validation")
	flag.StringVar(&opts.export, "export", "", "new export directory containing sensors.wdr and truth.wdr at EOF")
	flag.Int64Var(&opts.maxBytes, "max-bytes", 1<<30, "local journal quota; 1 MiB..1 TiB")
	flag.Int64Var(&opts.retention, "retention-seconds", 0, "local journal retention; zero retains until acknowledged export")
	flag.Parse()
	if *verify != "" {
		report, err := verifyExport(*verify)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(report)
		return
	}
	if err := run(os.Stdin, os.Stdout, os.Stderr, opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
