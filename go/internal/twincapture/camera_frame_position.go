package twincapture

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

// CameraFramePosition queues an immutable annotation for a captured frame.
// The socket, journal acknowledgement and retries run outside sensor callbacks.
func (r *Recorder) CameraFramePosition(position recording.CameraFramePosition) {
	if r == nil || r.positions == nil {
		return
	}
	record, err := position.Record()
	if err != nil {
		r.positions.dropped.Add(1)
		return
	}
	r.positions.enqueue(positionPacket{record})
}

type positionPacket struct{ record *pb.Record }

func (p positionPacket) size() int           { return proto.Size(p.record) + 128 }
func (p positionPacket) id() (string, error) { return p.record.Id, nil }
func (p positionPacket) write(_ string, commit func(*pb.Record) error) error {
	return commit(p.record)
}
