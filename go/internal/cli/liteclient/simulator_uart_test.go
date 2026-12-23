package liteclient

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestSimulatorUARTOnlyLoopback(t *testing.T) {
	for _, endpoint := range []string{"example.com:9000", "192.0.2.1:9000", "127.0.0.1:0", "127.0.0.1", "[::]:9000", "[::1%zone]:9000"} {
		if _, err := ParseSimulatorUART(endpoint); err == nil {
			t.Errorf("unexpectedly accepted %q", endpoint)
		}
	}
	for _, endpoint := range []string{"127.0.0.1:30000", "[::1]:30000"} {
		if addr, err := ParseSimulatorUART(endpoint); err != nil || addr.String() != endpoint {
			t.Errorf("parse %q = %v, %v", endpoint, addr, err)
		}
	}
}

func TestSimulatorUARTSerialTimeoutAndClear(t *testing.T) {
	host, emu := net.Pipe()
	defer host.Close()
	defer emu.Close()
	uart := &simulatorUART{Conn: host}
	var buf [1]byte
	if err := uart.SetReadTimeout(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if n, err := uart.Read(buf[:]); n != 0 || err != nil {
		t.Fatalf("timeout = %d, %v", n, err)
	}
	if err := uart.SetReadTimeout(-1); err != nil {
		t.Fatal(err)
	}
	go emu.Write([]byte("a"))
	if n, err := uart.Read(buf[:]); n != 1 || err != nil || buf[0] != 'a' {
		t.Fatalf("read after clearing deadline = %d, %v, %q", n, err, buf)
	}
}

func TestSimulatorUARTHandshakeHonorsCancellation(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			var data [1]byte
			conn.Read(data[:])
		}
		cancel()
	}()
	client := NewWendyLiteClient()
	if err := client.ConnectSimulatorUART(ctx, listener.Addr().String()); !errors.Is(err, context.Canceled) {
		t.Fatalf("handshake cancellation = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
}
