package backend

import (
	"errors"
	"github.com/wendylabsinc/wendy/go/hardware"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func (b *Backend) AudioDevices(session uint64) ([]*pb.AudioDevice, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return hardware.AudioDevices(ctx, pb.NewWendyAudioServiceClient(conn.Conn))
}
func (b *Backend) SetDefaultAudio(session uint64, id uint32, direction int32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return hardware.SetDefaultAudio(ctx, pb.NewWendyAudioServiceClient(conn.Conn), id, pb.AudioDeviceType(direction))
}
