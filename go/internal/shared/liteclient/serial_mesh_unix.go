//go:build linux || darwin

package liteclient

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"go.bug.st/serial"
	"golang.org/x/sys/unix"
)

// ConnectToUSBRelay uses a pollable tty. A stalled write or a vanished
// relay must release the Agent carrier worker so configuration can be reloaded.
func (c *WendyLiteClient) ConnectToUSBRelay(ctx context.Context, path string) error {
	return c.connectToSerial(ctx, path, openUSBTTY)
}

type usbTTY struct {
	*os.File
	timeout time.Duration // serial reader owns this after the handshake
}

func openUSBTTY(path string) (io.ReadWriteCloser, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if err = unix.IoctlSetInt(fd, unix.TIOCEXCL, 0); err == nil {
		err = configureUSBTTY(fd)
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &usbTTY{File: os.NewFile(uintptr(fd), path), timeout: serial.NoTimeout}, nil
}

func (p *usbTTY) SetReadTimeout(d time.Duration) error { p.timeout = d; return nil }
func (p *usbTTY) Read(b []byte) (int, error) {
	var until time.Time
	if p.timeout != serial.NoTimeout {
		until = time.Now().Add(p.timeout)
	}
	if err := p.SetReadDeadline(until); err != nil {
		return 0, err
	}
	n, err := p.File.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, nil
	}
	return n, err
}
func (p *usbTTY) Write(b []byte) (int, error) {
	if err := p.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return 0, err
	}
	return p.File.Write(b)
}
func (p *usbTTY) Close() error {
	if raw, err := p.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { _ = unix.IoctlSetInt(int(fd), unix.TIOCNXCL, 0) })
	}
	return p.File.Close()
}
