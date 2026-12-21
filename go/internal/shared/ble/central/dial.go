package central

import (
	"context"
	"fmt"
	"net"
)

// DialL2CAPContext opens an explicitly selected LE credit-based channel. Its
// setup context stops owning the stream on return; callers own cancellation
// during TLS and the returned connection's lifetime. Native GAP and channel
// calls each have a finite ten-second budget even on platforms without a
// native context API. No GATT service or device provisioning is assumed.
func DialL2CAPContext(ctx context.Context, address string, psm uint16) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if psm < 0x80 || psm > 0xff {
		return nil, fmt.Errorf("BLE mesh PSM must be 0x0080 through 0x00ff")
	}
	// Keep the bounded native setup on the carrier worker. Session shutdown
	// joins this worker, including closing a handle opened during cancellation.
	connection, err := Connect(address, 10)
	if err != nil {
		return nil, err
	}
	if ctx.Err() == nil {
		err = connection.OpenL2CAP(psm, 10)
	}
	if canceled := ctx.Err(); canceled != nil {
		connection.Close()
		return nil, canceled
	}
	if err != nil {
		connection.Close()
		return nil, fmt.Errorf("open BLE mesh channel: %w", err)
	}
	return NewL2CAPStream(connection), nil
}
