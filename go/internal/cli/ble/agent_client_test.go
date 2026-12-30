package ble

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// A device whose agent has stopped keeps the channel open: it accepts what it
// is sent and never answers.
func TestAgentHandshakeGivesUpOnASilentDevice(t *testing.T) {
	oldTimeout := agentHandshakeTimeout
	t.Cleanup(func() { agentHandshakeTimeout = oldTimeout })
	agentHandshakeTimeout = 50 * time.Millisecond

	local, device := net.Pipe()
	t.Cleanup(func() { device.Close() })
	received := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, device) // ends when the CLI closes the channel
		close(received)
	}()

	done := make(chan error, 1)
	go func() {
		_, err := handshakeAgent(local, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec -- no device answers
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handshake error = %v, want a timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake with a silent device never ended")
	}
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the channel to a silent device stayed open")
	}
}
