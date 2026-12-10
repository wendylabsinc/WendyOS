// Package recording sends durable application records to Wendy Data.
package recording

import (
	"fmt"
	"io"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

// Commit exchanges one packet and its local persistence acknowledgement on a
// connected SOCK_SEQPACKET socket. The caller owns its deadline and connection.
func Commit(conn io.ReadWriter, record *pb.Record) (pb.Ack_State, error) {
	packet, err := proto.Marshal(record)
	if err != nil {
		return pb.Ack_STATE_UNSPECIFIED, err
	}
	n, err := conn.Write(packet)
	if err != nil {
		return pb.Ack_STATE_UNSPECIFIED, err
	}
	if n != len(packet) {
		return pb.Ack_STATE_UNSPECIFIED, io.ErrShortWrite
	}
	var reply [8192]byte
	n, err = conn.Read(reply[:])
	if err != nil {
		return pb.Ack_STATE_UNSPECIFIED, err
	}
	var ack pb.Ack
	if err := proto.Unmarshal(reply[:n], &ack); err != nil {
		return pb.Ack_STATE_UNSPECIFIED, fmt.Errorf("decoding Wendy Data acknowledgement: %w", err)
	}
	if ack.Id != record.Id {
		return pb.Ack_STATE_UNSPECIFIED, fmt.Errorf("Wendy Data acknowledgement ID mismatch")
	}
	if ack.State != pb.Ack_COMMITTED && ack.State != pb.Ack_DUPLICATE {
		return ack.State, fmt.Errorf("Wendy Data rejected record: %s", ack.Error)
	}
	return ack.State, nil
}
