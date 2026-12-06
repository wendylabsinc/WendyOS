package perception

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

type RecordingReceipt struct {
	RecordID string `json:"record_id"`
	State    string `json:"state"`
}

type Recorder interface {
	Record(context.Context, Observation) (RecordingReceipt, error)
}

// WendyRecorder writes the actual durable Wendy Data protocol. A local state
// commit, a socket send and a cloud upload are separate from this acknowledgement.
type WendyRecorder struct{ Socket string }

func (r WendyRecorder) Record(ctx context.Context, observation Observation) (RecordingReceipt, error) {
	if r.Socket == "" {
		return RecordingReceipt{}, errors.New("Wendy Data observations stream is not configured")
	}
	payload, err := encode(observation)
	if err != nil {
		return RecordingReceipt{}, err
	}
	id := observationIdentity(observation)
	record := &pb.Record{Id: id, Payload: payload}
	for _, e := range observation.Evidence {
		if e.SampleID != 0 {
			record.Inputs = append(record.Inputs, &pb.SampleRef{SourceId: e.SourceID, SampleId: e.SampleID})
		}
	}
	return r.commit(ctx, record)
}

// RecordEvidence retains a bounded keyframe or audio clip, not a bulk media
// transport. Its content hash identifies exactly the bytes used by inference.
func (r WendyRecorder) RecordEvidence(ctx context.Context, payload []byte) (RecordingReceipt, error) {
	if len(payload) == 0 || len(payload) > 160<<10 {
		return RecordingReceipt{}, errors.New("evidence must contain 1..163840 bytes")
	}
	sum := sha256.Sum256(payload)
	return r.commit(ctx, &pb.Record{Id: hex.EncodeToString(sum[:]), Payload: payload})
}

func (r WendyRecorder) commit(ctx context.Context, record *pb.Record) (RecordingReceipt, error) {
	id := record.Id
	packet, err := proto.Marshal(record)
	if err != nil {
		return RecordingReceipt{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unixpacket", r.Socket)
	if err != nil {
		return RecordingReceipt{}, fmt.Errorf("connecting to Wendy Data: %w", err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return RecordingReceipt{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	n, err := conn.Write(packet)
	if err != nil {
		return RecordingReceipt{}, err
	}
	if n != len(packet) {
		return RecordingReceipt{}, io.ErrShortWrite
	}
	response := make([]byte, 8192)
	n, err = conn.Read(response)
	if err != nil {
		return RecordingReceipt{}, err
	}
	var ack pb.Ack
	if err := proto.Unmarshal(response[:n], &ack); err != nil {
		return RecordingReceipt{}, fmt.Errorf("decoding Wendy Data acknowledgement: %w", err)
	}
	if ack.Id != id {
		return RecordingReceipt{}, errors.New("Wendy Data acknowledgement ID mismatch")
	}
	if ack.State != pb.Ack_COMMITTED && ack.State != pb.Ack_DUPLICATE {
		return RecordingReceipt{}, fmt.Errorf("Wendy Data rejected observation: %s", ack.Error)
	}
	return RecordingReceipt{RecordID: id, State: ack.State.String()}, nil
}
