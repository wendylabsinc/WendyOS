package liteclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	usbCategory = 1
	usbChunk    = 1024
)
const (
	usbOpen byte = iota + 1
	usbAccept
	usbBusy
	usbExchange
	usbClose
	usbClosed
	usbUnsupported
)

var ErrUSBMeshUnsupported = errors.New("firmware does not support Lite USB mesh")

type usbMailbox struct {
	reply chan []byte
}

// SupportsUSBMesh reports the firmware capability negotiated at handshake.
func (c *WendyLiteClient) SupportsUSBMesh() bool {
	return c.peerProtocolVersion.Minor >= 1 && c.peerUSBMeshSupported
}

// OpenUSBMesh opens one ordered byte stream on an already connected serial
// client. Management continues through the same client. The caller owns the
// client and must close it after a stream ends or an exchange fails. An explicit
// BUSY or UNSUPPORTED response leaves the management connection reusable.
func (c *WendyLiteClient) OpenUSBMesh(ctx context.Context) (net.Conn, error) {
	l, ok := c.link.(*directLink)
	if !ok || !l.isSerial {
		return nil, errors.New("Lite USB mesh requires a direct serial connection")
	}
	if !c.SupportsUSBMesh() {
		return nil, ErrUSBMeshUnsupported
	}
	m := &usbMailbox{reply: make(chan []byte, 1)}
	if !l.mesh.CompareAndSwap(nil, m) {
		return nil, errors.New("USB mesh already opened on this connection")
	}
	exchange := func(ctx context.Context, body []byte) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := l.sendFrame(usbCategory, body); err != nil {
			return nil, err
		}
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case r := <-m.reply:
			return r, nil
		case <-c.Done():
			return nil, io.ErrClosedPipe
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errors.New("USB mesh response timed out")
		}
	}
	reply, err := exchange(ctx, []byte{usbOpen, 1})
	if err != nil {
		return nil, err
	}
	if len(reply) != 2 || reply[0] != usbAccept || reply[1] != 1 {
		if len(reply) == 1 && reply[0] == usbUnsupported {
			l.mesh.CompareAndSwap(m, nil)
			return nil, ErrUSBMeshUnsupported
		}
		if len(reply) == 1 && reply[0] == usbBusy {
			l.mesh.CompareAndSwap(m, nil)
			return nil, errors.New("Lite USB mesh busy or mesh participation unavailable")
		}
		return nil, fmt.Errorf("Lite USB mesh open refused: %x", reply)
	}
	return startUSBStream(ctx, exchange), nil
}

type usbStream struct {
	net.Conn
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *usbStream) Close() error {
	s.cancel()
	err := s.Conn.Close()
	<-s.done
	return err
}

// Isolate a slow TLS reader from both the serial reader and outbound TLS
// writes. net.Pipe supplies independent read/write deadlines. Each direction
// holds at most one worker chunk and one mailbox chunk.
func startUSBStream(parent context.Context, exchange func(context.Context, []byte) ([]byte, error)) net.Conn {
	app, pump := net.Pipe()
	ctx, cancel := context.WithCancel(parent)
	s := &usbStream{Conn: app, cancel: cancel, done: make(chan struct{})}
	outbound := make(chan []byte)
	inbound := make(chan []byte, 1)
	go func() {
		for {
			var chunk [usbChunk]byte
			n, err := pump.Read(chunk[:])
			if err != nil {
				return
			}
			select {
			case outbound <- chunk[:n]:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		for {
			select {
			case b := <-inbound:
				if _, err := pump.Write(b); err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		defer close(s.done)

		// CLOSE is ordered after any in-flight exchange. The physical owner
		// tears down the link on exit, including after transport failure.
		defer func() {
			cancel()
			pump.Close()
			cleanup, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			_, _ = exchange(cleanup, []byte{usbClose})
		}()
		credit := true
		busy := true
		timer := time.NewTimer(time.Hour)
		defer timer.Stop()
		for ctx.Err() == nil {
			var tx <-chan []byte
			if credit {
				tx = outbound
			}
			var payload []byte
			if busy {
				select {
				case payload = <-tx:
				default:
				}
			} else {
				timer.Reset(10 * time.Millisecond)
				select {
				case payload = <-tx:
				case <-timer.C:
				case <-ctx.Done():
					return
				}
			}
			body := make([]byte, 2, 2+len(payload))
			body[0] = usbExchange
			if len(inbound) < cap(inbound) {
				body[1] = 1
			}
			reply, err := exchange(ctx, append(body, payload...))
			if err != nil || len(reply) < 2 || len(reply) > usbChunk+2 || reply[0] != usbExchange || reply[1] > 1 {
				return
			}
			credit = reply[1] == 1
			if len(reply) > 2 {
				if body[1] == 0 {
					return
				}
				inbound <- reply[2:]
			}
			busy = len(payload) > 0 || len(reply) > 2
		}
	}()
	return s
}
