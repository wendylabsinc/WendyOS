//go:build windows

package liteclient

import (
	"context"
	"io"
	"os"
	"time"

	"go.bug.st/serial"
)

// The platform serial driver owns the exclusive port. Keep the ESP32's modem
// control lines deasserted while probing for WendyCom.
func (c *WendyLiteClient) ConnectToUSBRelay(ctx context.Context, path string) error {
	return c.connectToSerial(ctx, path, func(path string) (io.ReadWriteCloser, error) {
		port, err := serial.Open(path, &serial.Mode{
			BaudRate: 115200, DataBits: 8, StopBits: serial.OneStopBit,
			InitialStatusBits: &serial.ModemOutputBits{},
		})
		if err != nil {
			return nil, err
		}
		return &windowsUSBPort{port}, nil
	})
}

// The serial driver's overlapped write has no deadline. Purge a stalled write
// and join the cancellation before allowing another write on this port.
type windowsUSBPort struct{ serial.Port }

func (p *windowsUSBPort) Write(data []byte) (int, error) {
	done := make(chan struct{})
	timer := time.AfterFunc(2*time.Second, func() {
		_ = p.ResetOutputBuffer()
		close(done)
	})
	n, err := p.Port.Write(data)
	if !timer.Stop() {
		<-done
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}
