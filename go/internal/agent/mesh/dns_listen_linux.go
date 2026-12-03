//go:build linux

package mesh

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenGateway binds the DNS listener for one app bridge, to the gateway
// address and to the bridge interface that owns it. The address alone is not
// enough: it is a local address of the host, so the host accepts a query for
// it from any interface, including another app's bridge. Bound to the device,
// the listener does not hear another bridge, which is what lets a per-bridge
// limit stand for a per-app one. A process in the host network namespace is
// still answered, and spends this bridge's budget: the kernel treats its query
// to a local address as arriving on the interface that owns the address.
func listenGateway(gatewayIP string, port int) (net.PacketConn, error) {
	device, err := interfaceOwning(gatewayIP)
	if err != nil {
		return nil, err
	}
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, device)
		}); err != nil {
			return err
		}
		return bindErr
	}}
	return config.ListenPacket(context.Background(), "udp", net.JoinHostPort(gatewayIP, strconv.Itoa(port)))
}

func interfaceOwning(address string) (string, error) {
	want := net.ParseIP(address)
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.Equal(want) {
				return iface.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no interface has address %s", address)
}
