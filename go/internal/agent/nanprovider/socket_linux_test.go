package nanprovider

import (
	"context"
	"errors"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNANSocketMark(t *testing.T) {
	lc := net.ListenConfig{Control: boundSocket("lo")}
	pc, err := lc.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	if errors.Is(err, unix.EPERM) {
		t.Skip("socket marking requires CAP_NET_ADMIN or CAP_NET_RAW")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	raw, err := pc.(*net.UDPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) {
		mark, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK)
		if err != nil || mark != 0x10000000 {
			t.Errorf("NAN socket mark %#x, error %v", mark, err)
		}
		iface, err := unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
		if err != nil || iface != "lo" {
			t.Errorf("bound interface %q, error %v", iface, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
