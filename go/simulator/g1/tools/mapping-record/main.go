// mapping-record commits live mapping records to Wendy Data before acknowledging.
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
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

const schema = "wendy.background-map.v1"
const appID = "sh.wendy.simulator.mapping"
const stream = "mapping"
const maxPacket = 128 << 10

type row struct {
	Schema       string          `json:"schema"`
	RunID        string          `json:"run_id"`
	Sequence     *uint64         `json:"sequence"`
	Kind         string          `json:"kind"`
	Epoch        *uint64         `json:"epoch"`
	SimulationNS *int64          `json:"simulation_ns"`
	Payload      json.RawMessage `json:"payload"`
}

type acknowledgement struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type options struct {
	store, socket, export string
	maxBytes, retention   int64
	timeout               time.Duration
}

func parseRecord(raw []byte) (*pb.Record, error) {
	if len(raw) == 0 || len(raw) > maxPacket {
		return nil, errors.New("record must contain 1..128 KiB")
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
	if r.Kind != "observation" && r.Kind != "localization" && r.Kind != "map_revision" {
		return nil, errors.New("unsupported mapping record kind")
	}
	payload := bytes.TrimSpace(r.Payload)
	if len(payload) < 2 || payload[0] != '{' {
		return nil, errors.New("mapping payload must be an object")
	}
	return &pb.Record{
		Id: fmt.Sprintf("%s/%d", r.RunID, *r.Sequence), Payload: bytes.Clone(raw),
		// Preserve simulation acquisition time. The agent records its own
		// receipt clock; a simulator timestamp is never a Linux boot clock.
		Timing: &pb.SampleTiming{Clock: fmt.Sprintf("MUJOCO_SIMULATION/%s/%d", r.RunID, *r.Epoch),
			Count: 1, TimestampsNanos: []int64{*r.SimulationNS}},
	}, nil
}

func send(path string, r *pb.Record, timeout time.Duration) (*pb.Ack, error) {
	raw, err := proto.Marshal(r)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unixpacket", path, timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	n, err := conn.Write(raw)
	if err != nil {
		return nil, err
	}
	if n != len(raw) {
		return nil, io.ErrShortWrite
	}
	response := make([]byte, 4096)
	n, err = conn.Read(response)
	if err != nil {
		return nil, err
	}
	ack := new(pb.Ack)
	if err = proto.Unmarshal(response[:n], ack); err != nil {
		return nil, err
	}
	if ack.Id != r.Id {
		return nil, errors.New("acknowledgement ID mismatch")
	}
	if ack.State != pb.Ack_COMMITTED && ack.State != pb.Ack_DUPLICATE && ack.State != pb.Ack_REJECTED {
		return nil, errors.New("invalid acknowledgement state")
	}
	return ack, nil
}

func exportRecords(manager *data.Manager, path string) (retErr error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	if err = manager.ExportRecording(appID, "", stream, func(r *pb.StoredRecord) error {
		return data.WriteRecording(f, r)
	}); err != nil {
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
	if (opts.store == "") == (opts.socket == "") || opts.export != "" && opts.store == "" {
		return errors.New("choose exactly one of --store or --socket; --export requires --store")
	}
	if opts.timeout <= 0 || opts.timeout > time.Minute {
		return errors.New("timeout must be positive and at most one minute")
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
				duplicate, err = manager.RecordStream(appID, "", stream, cfg, record)
				if err == nil {
					ack.State = "COMMITTED"
					if duplicate {
						ack.State = "DUPLICATE"
					}
				}
			} else {
				var received *pb.Ack
				received, err = send(opts.socket, record, opts.timeout)
				if err == nil {
					ack.State, ack.Error = received.State.String(), received.Error
				} else {
					// Transport failure has an uncertain outcome. Never label it
					// committed or rejected; the producer retries the same ID.
					ack.State = "RETRY"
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
		if err := exportRecords(manager, opts.export); err != nil {
			return err
		}
	}
	fmt.Fprintf(diagnostic, "mapping recorder: %d committed, %d duplicates, %d rejected\n", committed, duplicates, rejected)
	return nil
}

func main() {
	var opts options
	flag.StringVar(&opts.store, "store", "", "local Wendy Data store for host validation")
	flag.StringVar(&opts.socket, "socket", "", "agent-injected durable mapping.sock")
	flag.StringVar(&opts.export, "export", "", "new .wdr export at EOF; requires --store")
	flag.Int64Var(&opts.maxBytes, "max-bytes", 64<<20, "local journal quota; 1 MiB..1 TiB")
	flag.Int64Var(&opts.retention, "retention-seconds", 0, "local journal retention; zero retains until acknowledged export")
	flag.DurationVar(&opts.timeout, "timeout", 5*time.Second, "socket acknowledgement timeout")
	flag.Parse()
	if err := run(os.Stdin, os.Stdout, os.Stderr, opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
