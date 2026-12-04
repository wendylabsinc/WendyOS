//go:build linux || darwin

package localmesh

import (
	"net"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

// tcpInterfaceCarrier classifies the address selected by the established socket.
// An mDNS response may have arrived on a different interface.
func tcpInterfaceCarrier(addr *net.TCPAddr) string {
	if addr.IP == nil || addr.IP.IsLoopback() || addr.IP.IsUnspecified() {
		return "tcp"
	}
	interfaces, _ := net.Interfaces()
	name := tcpSocketInterface(addr, interfaces, (*net.Interface).Addrs)
	if name == "" {
		return "tcp"
	}
	if addr.IP.IsLinkLocalUnicast() {
		for _, usb := range discovery.USBDirectCandidates() {
			if usb.Interface == name {
				return "usb"
			}
		}
	}
	return tcpLANCarrier(name)
}

// Match the socket's own address, including IPv6 scope. An address assigned
// to multiple interfaces without a distinguishing zone is ambiguous.
func tcpSocketInterface(addr *net.TCPAddr, interfaces []net.Interface, addresses func(*net.Interface) ([]net.Addr, error)) string {
	matched := ""
	for i := range interfaces {
		iface := &interfaces[i]
		if addr.Zone != "" && addr.Zone != iface.Name && addr.Zone != strconv.Itoa(iface.Index) {
			continue
		}
		addrs, err := addresses(iface)
		if err != nil {
			continue
		}
		for _, assigned := range addrs {
			network, ok := assigned.(*net.IPNet)
			if ok && network.IP.Equal(addr.IP) {
				if matched != "" {
					return ""
				}
				matched = iface.Name
				break
			}
		}
	}
	return matched
}
