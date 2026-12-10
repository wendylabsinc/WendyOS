package perception

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

func TestWendyRecorderDurableProtocol(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Wendy durable sockets use Linux SOCK_SEQPACKET")
	}
	dir := t.TempDir()
	manager, err := data.NewManager(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "stream.sock")
	listener, err := net.Listen("unixpacket", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	result := make(chan error, 1)
	go func() {
		for i := 0; i < 2; i++ {
			conn, err := listener.Accept()
			if err != nil {
				result <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			packet := make([]byte, 65536)
			n, err := conn.Read(packet)
			if err != nil {
				conn.Close()
				result <- err
				return
			}
			var record pb.Record
			if err := proto.Unmarshal(packet[:n], &record); err != nil {
				conn.Close()
				result <- err
				return
			}
			duplicate, err := manager.RecordStream("test-perception", "", "observations", appconfig.RecordingStream{Mode: "durable", MediaType: "application/json", Schema: ObservationSchema, Model: "wendy-perception"}, &record)
			ack := pb.Ack{Id: record.Id, State: pb.Ack_COMMITTED}
			if duplicate {
				ack.State = pb.Ack_DUPLICATE
			}
			if err != nil {
				ack.State = pb.Ack_REJECTED
				ack.Error = err.Error()
			}
			encoded, _ := proto.Marshal(&ack)
			_, writeErr := conn.Write(encoded)
			conn.Close()
			if err = errors.Join(err, writeErr); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	o := observation("sensor", "temperature", 0, Number(20))
	o.Evidence = []Evidence{{SourceID: "v4l2:/dev/video0", SampleID: 42, Retained: false}}
	recorder := WendyRecorder{Socket: socket}
	for _, want := range []string{"COMMITTED", "DUPLICATE"} {
		receipt, err := recorder.Record(context.Background(), o)
		if err != nil || receipt.State != want {
			t.Fatalf("receipt %+v %v, want %s", receipt, err, want)
		}
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	count := 0
	err = manager.ExportRecording("test-perception", "", "observations", func(stored *pb.StoredRecord) error {
		count++
		var decoded Observation
		if err := json.Unmarshal(stored.Record.Payload, &decoded); err != nil {
			return err
		}
		if decoded.ID != o.ID || decoded.Origin != o.Origin || !decoded.At.Equal(o.At) {
			return errors.New("recorded provenance changed")
		}
		if len(stored.Record.Inputs) != 1 || stored.Record.Inputs[0].SampleId != 42 {
			return errors.New("recorded camera input reference missing")
		}
		return nil
	})
	if err != nil || count != 1 {
		t.Fatalf("export count %d, error %v", count, err)
	}
}

func TestRetrievedMediaEvidence(t *testing.T) {
	dir := os.Getenv("WENDY_PERCEPTION_TEST_MEDIA")
	if dir == "" {
		t.Skip("no retrieved media exports supplied")
	}
	read := func(stream string, fn func(*pb.StoredRecord)) {
		t.Helper()
		file, err := os.Open(filepath.Join(dir, stream+".wdr"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		for {
			record, _, err := data.ReadRecording(file)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if record.AppId != "dev.wendy.perception" || record.Stream != stream {
				t.Fatal("wrong export owner")
			}
			fn(record)
		}
	}
	retained := map[string]bool{}
	for _, kind := range []string{"frames", "audio"} {
		read(kind, func(record *pb.StoredRecord) {
			payload := record.Record.Payload
			digest := sha256.Sum256(payload)
			if record.Record.Id != hex.EncodeToString(digest[:]) {
				t.Fatal("evidence digest differs from bytes")
			}
			if kind == "frames" {
				image, err := jpeg.DecodeConfig(bytes.NewReader(payload))
				if err != nil || image.Width < 1 || image.Height < 1 || max(image.Width, image.Height) > 640 {
					t.Fatalf("invalid recorded keyframe: %v", err)
				}
			} else if len(payload) < 44 || string(payload[:4]) != "RIFF" || string(payload[8:12]) != "WAVE" {
				t.Fatal("invalid recorded WAV")
			}
			retained[record.Record.Id] = true
		})
	}
	properties := map[string]bool{}
	entity := os.Getenv("WENDY_PERCEPTION_TEST_ENTITY")
	read("observations", func(record *pb.StoredRecord) {
		var observation Observation
		if err := json.Unmarshal(record.Record.Payload, &observation); err != nil {
			t.Fatal(err)
		}
		if entity != "" && observation.Entity != entity || entity == "" && !strings.HasPrefix(observation.Source, "media-check-") {
			return
		}
		if err := observation.Validate(); err != nil {
			t.Fatal(err)
		}
		if observation.Property == "capture_available" && observation.Quality == "unavailable" {
			return
		}
		if observation.Origin != "replayed" || len(observation.Evidence) == 0 {
			t.Fatal("media check provenance missing")
		}
		for _, ref := range observation.Evidence {
			if !ref.Retained || !retained[ref.RecordID] || ref.SHA256 != ref.RecordID {
				t.Fatal("media observation has no matching retained input")
			}
		}
		properties[observation.Property] = true
	})
	for _, property := range []string{"objects", "sound", "transcript", "description"} {
		if !properties[property] {
			t.Fatalf("missing recorded model output %s", property)
		}
	}
	t.Logf("verified %d retained media inputs, their CRCs and SHA-256, and all four model output joins", len(retained))
}

// Set this only to a retrieved device export. Ordinary tests do not manufacture
// a fixture and claim it proves that the deployed service recorded anything.
func TestRetrievedDeviceRecording(t *testing.T) {
	path := os.Getenv("WENDY_PERCEPTION_TEST_EXPORT")
	if path == "" {
		t.Skip("no retrieved device recording supplied")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	count := 0
	for {
		stored, _, err := data.ReadRecording(f)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var observation Observation
		if err := json.Unmarshal(stored.Record.Payload, &observation); err != nil {
			t.Fatal(err)
		}
		if err := observation.Validate(); err != nil {
			t.Fatal(err)
		}
		if stored.Record.Id != observationIdentity(observation) || stored.StreamDescriptor.Schema != ObservationSchema || stored.AppId != "dev.wendy.perception" {
			t.Fatal("wrong recording identity or schema")
		}
		if observation.Origin != "simulated" {
			t.Fatal("verification data lost its simulated origin")
		}
		count++
	}
	if count < 22 {
		t.Fatalf("incomplete device run: %d records", count)
	}
	t.Logf("verified %d device records, including framing CRCs, identity, schema and origin", count)
}
