package liteclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"
)

// ParseSimulatorUART accepts the literal loopback endpoint printed by a local
// simulator. It never resolves a hostname or dials a physical serial port.
func ParseSimulatorUART(address string) (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("expected a loopback UART address such as sim-uart:127.0.0.1:PORT")
	}
	return addr, nil
}

// ConnectSimulatorUART uses the regular serial mode switch, escaped frames,
// and idle keepalives over an emulator's loopback TCP serial port.
func (c *WendyLiteClient) ConnectSimulatorUART(ctx context.Context, address string) error {
	addr, err := ParseSimulatorUART(address)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return err
	}
	return c.connectSerialLink(ctx, newSerialLinkConn(&simulatorUART{Conn: conn}))
}

// simulatorUART adapts the serial driver's per-read timeout convention to a
// TCP stream. Only the serial read loop accesses readTimeout.
type simulatorUART struct {
	net.Conn
	readTimeout time.Duration
}

func (c *simulatorUART) SetReadTimeout(d time.Duration) error {
	c.readTimeout = d
	if d <= 0 {
		return c.SetReadDeadline(time.Time{})
	}
	return nil
}

func (c *simulatorUART) Read(p []byte) (int, error) {
	if c.readTimeout > 0 {
		if err := c.SetReadDeadline(time.Now().Add(c.readTimeout)); err != nil {
			return 0, err
		}
	}
	n, err := c.Conn.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, nil
	}
	return n, err
}

func (c *simulatorUART) Write(p []byte) (int, error) {
	// Bound serial close's final mode-switch write even if the emulator stalls.
	if err := c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}
