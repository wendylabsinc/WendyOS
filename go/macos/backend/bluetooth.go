package backend

import (
	"errors"
	"github.com/wendylabsinc/wendy/go/hardware"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func (b *Backend) BluetoothScan(session uint64) ([]*pb.DiscoveredBluetoothPeripheral, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return hardware.ScanBluetooth(ctx, pb.NewWendyBluetoothServiceClient(conn.Conn), 5*time.Second)
}

// Actions are explicit: connect, pair and connect, disconnect, or forget.
func (b *Backend) BluetoothAction(session uint64, address string, action int32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return hardware.Bluetooth(ctx, pb.NewWendyBluetoothServiceClient(conn.Conn), address, hardware.BluetoothAction(action))
}
