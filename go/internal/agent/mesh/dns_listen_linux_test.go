//go:build linux

package mesh

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// A gateway address is a local address of the host, so without this a
// container on another bridge, or on the host network, could send its queries
// to this bridge's listener and spend this app's budget.
func TestDNSListenerHearsOnlyItsOwnInterface(t *testing.T) {
	s, _, _ := startTestDNS(t, "")
	s.mu.Lock()
	conn := s.listeners["127.0.0.1"].srv.PacketConn.(*net.UDPConn)
	s.mu.Unlock()

	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var device string
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		device, optErr = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
	}); err != nil {
		t.Fatal(err)
	}
	if optErr != nil {
		t.Fatal(optErr)
	}
	if device != "lo" {
		t.Fatalf("listener on 127.0.0.1 is bound to device %q; want lo, the interface that owns the address", device)
	}
}
