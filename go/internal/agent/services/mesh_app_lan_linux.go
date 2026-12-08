//go:build linux

package services

import (
	"context"
	"net"
	"net/netip"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"golang.org/x/sys/unix"
)

func dialOnPhysicalLAN(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	ip := addr.Addr()
	routes, err := netlink.RouteGet(net.IP(ip.AsSlice()))
	if err != nil {
		return nil, err
	}
	for _, route := range routes {
		iface, err := net.InterfaceByIndex(route.LinkIndex)
		if err != nil || len(route.Gw) != 0 || (ip.Zone() != "" && iface.Name != ip.Zone()) || !localmesh.IsPhysicalLANInterface(iface.Name) {
			continue
		}
		if ip.Is6() && ip.IsLinkLocalUnicast() {
			addr = netip.AddrPortFrom(ip.WithZone(iface.Name), addr.Port())
		}
		dialer := net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
			var sockErr error
			err := raw.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface.Name)
				if sockErr == nil {
					sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DONTROUTE, 1)
				}
			})
			if err != nil {
				return err
			}
			return sockErr
		}}
		return dialer.DialContext(ctx, "tcp", addr.String())
	}
	return nil, meshsession.ErrNoRoute
}
