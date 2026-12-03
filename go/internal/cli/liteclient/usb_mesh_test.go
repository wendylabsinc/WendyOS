package liteclient

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestLegacyUSBMeshOpenLeavesSerialUnclaimed(t *testing.T) {
	client := NewWendyLiteClient()
	l := newSerialLinkConn(&recordingConn{})
	client.link = l
	client.peerProtocolVersion = protocolVersion{Major: 2, Minor: 0}
	if _, err := client.OpenUSBMesh(context.Background()); err == nil || l.mesh.Load() != nil {
		t.Fatal("legacy management connection claimed")
	}
}

func TestUSBStreamCreditDeadlineAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polled := make(chan struct{})
	stream := startUSBStream(ctx, func(ctx context.Context, b []byte) ([]byte, error) {
		if b[0] == usbClose {
			return []byte{usbClosed}, nil
		}
		select {
		case <-polled:
		default:
			close(polled)
		}
		return []byte{usbExchange, 0}, nil
	})
	defer stream.Close()
	<-polled
	if err := stream.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, err := stream.Write(make([]byte, 4*usbChunk))
	if !errors.Is(err, os.ErrDeadlineExceeded) || n > usbChunk {
		t.Fatalf("uncredited write: %d, %v", n, err)
	}
	if _, err := stream.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("missing read deadline", err)
	}
	if err := stream.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { _, err := stream.Read(make([]byte, 1)); stopped <- err }()
	cancel()
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("read survived cancel")
		}
	case <-time.After(time.Second):
		t.Fatal("stalled read survived cancellation")
	}
}

func TestUSBStreamRejectsMalformedExchange(t *testing.T) {
	for _, reply := range [][]byte{{usbClosed}, {usbExchange, 2}, {usbAccept, 1}, make([]byte, usbChunk+3)} {
		stream := startUSBStream(context.Background(), func(context.Context, []byte) ([]byte, error) { return reply, nil })
		if _, err := stream.Read(make([]byte, 1)); err == nil {
			t.Fatal("malformed exchange delivered data")
		}
		_ = stream.Close()
	}
}

var _ net.Conn = (*usbStream)(nil)

func TestUSBMeshExplicitRefusalAllowsRetry(t *testing.T) {
	client := NewWendyLiteClient()
	host, relay := net.Pipe()
	defer host.Close()
	defer relay.Close()
	link := newSerialLinkConn(host)
	client.link = link
	client.peerProtocolVersion = protocolVersion{Major: 2, Minor: 1}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, refusal := range []byte{usbBusy, usbUnsupported} {
		reply := make(chan error, 1)
		go func() {
			var frame [headerSize + 2]byte
			_, err := io.ReadFull(relay, frame[:])
			if err == nil {
				link.mesh.Load().reply <- []byte{refusal}
			}
			reply <- err
		}()
		if _, err := client.OpenUSBMesh(ctx); err == nil || link.mesh.Load() != nil {
			t.Fatal("refused open retained the serial mailbox")
		}
		if err := <-reply; err != nil {
			t.Fatal(err)
		}
	}
}
