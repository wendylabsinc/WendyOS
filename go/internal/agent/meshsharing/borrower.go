package meshsharing

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshwire"
	"io"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Borrow negotiates on a caller-owned mesh socket. The returned control socket
// must remain open and run KeepLease for the lifetime of the borrowed routes.
func Borrow(ctx context.Context, credentials *localmesh.Credentials, gateway meshid.Device, raw net.Conn) (net.Conn, meshwire.InternetConfig, error) {
	conn, lease, err := negotiateGatewayLease(ctx, credentials, gateway, raw)
	if err != nil {
		return nil, meshwire.InternetConfig{}, err
	}
	config := meshwire.InternetConfig{Address4: lease.address4().String(), MTU: 1280}
	if lease.IPv6 {
		config.Address6 = lease.address6().String()
	}
	return conn, config, nil
}

// KeepLease closes control on cancellation, expiry or heartbeat failure. The
// caller withdraws the packet path as soon as this returns.
func KeepLease(ctx context.Context, control net.Conn) error {
	defer control.Close()
	stop := context.AfterFunc(ctx, func() { control.Close() })
	defer stop()
	ticker := time.NewTicker(leaseHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if err := control.SetDeadline(time.Now().Add(leaseHeartbeatInterval)); err != nil {
			return err
		}
		if err := writeControl(control, []byte{leaseHeartbeat}); err != nil {
			return err
		}
		var reply [1]byte
		if _, err := io.ReadFull(control, reply[:]); err != nil {
			return err
		}
		if reply[0] != leaseHeartbeat {
			return errors.New("invalid gateway heartbeat")
		}
	}
}
