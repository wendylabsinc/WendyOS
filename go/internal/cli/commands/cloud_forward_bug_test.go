package commands

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// halfCloseConn wraps a net.Conn and allows its read side and write side to
// be closed independently, simulating TCP half-close for net.Pipe connections.
type halfCloseConn struct {
	net.Conn
	mu       sync.Mutex
	readEOF  bool // true once the read side has been "half-closed" (EOF signalled)
	writeEOF bool // true once the write side has been "half-closed"
}

func (h *halfCloseConn) Read(b []byte) (int, error) {
	h.mu.Lock()
	eof := h.readEOF
	h.mu.Unlock()
	if eof {
		return 0, io.EOF
	}
	return h.Conn.Read(b)
}

func (h *halfCloseConn) Write(b []byte) (int, error) {
	h.mu.Lock()
	eof := h.writeEOF
	h.mu.Unlock()
	if eof {
		return 0, io.ErrClosedPipe
	}
	return h.Conn.Write(b)
}

// CloseRead signals EOF to future Read calls without closing the underlying conn.
func (h *halfCloseConn) CloseRead() {
	h.mu.Lock()
	h.readEOF = true
	h.mu.Unlock()
	// The readEOF flag is only checked at the top of Read, so it cannot
	// interrupt a Read already parked inside the underlying net.Pipe. A real
	// TCP half-close makes the peer's blocked Read return; mirror that here by
	// expiring the read deadline, which unblocks any in-flight underlying Read.
	// Without this, a relay goroutine that entered net.Pipe.Read before this
	// flag was set would block forever (flaky "relay did not finish" hang).
	_ = h.Conn.SetReadDeadline(time.Now().Add(-time.Second))
}

// CloseWrite signals an error to future Write calls without closing the underlying conn.
func (h *halfCloseConn) CloseWrite() {
	h.mu.Lock()
	h.writeEOF = true
	h.mu.Unlock()
}

// TestServeTunnelConn_HalfCloseDataLoss verifies that the relay keeps the
// return path open after the client finishes sending.
//
// Root cause (fixed): serveTunnelConn waited on <-done only ONCE, but done
// has capacity 2. When the client finished sending, the client->tunnel
// io.Copy completed and sent to done. The function returned after a single
// <-done, triggering deferred closes that killed the tunnel->client relay
// before the backend response arrived. Result: 0-byte responses.
//
// Fix: the client->tunnel copy ending does not end the relay. Only the
// tunnel->client copy ending does, or ctx.
func TestServeTunnelConn_HalfCloseDataLoss(t *testing.T) {
	const payload = "hello from backend"

	// Create the two pipe pairs.
	clientPipe, tcpPipe := net.Pipe()
	backendPipe, tunnelPipe := net.Pipe()

	// Wrap both relay-owned ends so we can inject half-close behaviour.
	tcpConn := &halfCloseConn{Conn: tcpPipe}
	tunnelConn := &halfCloseConn{Conn: tunnelPipe}

	// responseRecv collects what the client reads from the relay.
	responseRecv := make(chan string, 1)

	// Client goroutine: send request, signal half-close (read-EOF on the
	// relay's tcpConn), then read the response.
	go func() {
		// Send the request.
		_, _ = clientPipe.Write([]byte("request"))
		// Simulate half-close: tell the relay's tcpConn.Read to return EOF.
		// This makes relay(tunnelConn, tcpConn) finish.
		tcpConn.CloseRead()
		// Now read whatever the relay forwards back to us.
		buf := make([]byte, 512)
		_ = clientPipe.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, _ := clientPipe.Read(buf)
		responseRecv <- string(buf[:n])
	}()

	// Backend goroutine: read request, pause (to widen the race), send response.
	go func() {
		buf := make([]byte, 512)
		_, _ = backendPipe.Read(buf)
		// Pause to widen the race window: by the time we send the response,
		// the client->tunnel relay goroutine will have finished. With the bug
		// (single <-done), testRelayBothDirs returns here and deferred closes
		// kill tunnelConn before Write below can propagate.
		time.Sleep(30 * time.Millisecond)
		_, _ = backendPipe.Write([]byte(payload))
		// Signal EOF to the relay's tunnel->client direction.
		tunnelConn.CloseRead()
		_ = backendPipe.Close()
	}()

	// Run the relay.
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		relayTunnel(context.Background(), tcpConn, tunnelConn)
	}()

	// Wait for the client to receive its response.
	select {
	case resp := <-responseRecv:
		if resp != payload {
			t.Errorf("client received %q; want %q — response was dropped by premature relay teardown", resp, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("test timed out waiting for client response")
	}

	select {
	case <-relayDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not finish within timeout")
	}
}

// Ensure the standard library's bytes.Buffer implements io.ReadWriteCloser
// (used as a compile-time check only, not in tests).
var _ io.ReadWriteCloser = (*nopCloser)(nil)

type nopCloser struct{ *bytes.Buffer }

func (nopCloser) Close() error { return nil }

func TestRelayTunnelCancellation(t *testing.T) {
	client, tcp := net.Pipe()
	backend, tunnel := net.Pipe()
	defer client.Close()
	defer backend.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { relayTunnel(ctx, tcp, tunnel); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled relay did not stop")
	}
}

func TestRelayTunnelForwardsClientEOF(t *testing.T) {
	const response = "response after request EOF"
	for _, fullClose := range []bool{false, true} {
		name := "half-close"
		if fullClose {
			name = "disconnect"
		}
		t.Run(name, func(t *testing.T) {
			client, local := loopbackConn(t)
			tunnel, device := loopbackConn(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			deadline := time.Now().Add(3 * time.Second)
			_ = client.SetDeadline(deadline)
			_ = device.SetDeadline(deadline)
			done := make(chan struct{})
			go func() { relayTunnel(ctx, local, tunnel); close(done) }()

			if _, err := io.WriteString(client, forwardedRequest); err != nil {
				t.Fatal(err)
			}
			if fullClose {
				if err := client.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := client.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			request, err := io.ReadAll(device)
			if err != nil || string(request) != forwardedRequest {
				t.Fatalf("device read %q, %v, want %q and clean EOF", request, err, forwardedRequest)
			}
			if !fullClose {
				if _, err := io.WriteString(device, response); err != nil {
					t.Fatal(err)
				}
			}
			_ = device.Close()
			if !fullClose {
				got, err := io.ReadAll(client)
				if err != nil || string(got) != response {
					t.Fatalf("client read %q, %v, want %q and clean EOF", got, err, response)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("forward did not stop")
			}
		})
	}
}

func TestRelayTunnelForwardsDeviceEOF(t *testing.T) {
	client, local := loopbackConn(t)
	tunnel, device := loopbackConn(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = client.SetDeadline(deadline)
	_ = device.SetDeadline(deadline)
	done := make(chan struct{})
	go func() { defer close(done); relayTunnel(ctx, local, tunnel) }()
	if _, err := io.WriteString(device, "device first"); err != nil {
		t.Fatal(err)
	}
	if err := device.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(client); err != nil || string(got) != "device first" {
		t.Fatalf("client read %q, %v", got, err)
	}
	if _, err := io.WriteString(client, "client after EOF"); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(device); err != nil || string(got) != "client after EOF" {
		t.Fatalf("device read %q, %v", got, err)
	}
	<-done
}
