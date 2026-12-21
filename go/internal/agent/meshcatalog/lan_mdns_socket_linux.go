//go:build linux

package meshcatalog

import (
	"context"
	"net"
	"os"
	"strconv"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

type lanMDNSSocket struct {
	conn  net.PacketConn
	group *net.UDPAddr
	read  func([]byte) (int, int, net.Addr, error)
	write func([]byte, net.Addr) error
}

func newLANMDNSSocket(ctx context.Context, iface *net.Interface, source net.IP, multicast bool) (*lanMDNSSocket, error) {
	network, host, port := "udp4", source.String(), "0"
	group := *mdnsGroup
	v6 := source.To4() == nil
	if v6 {
		network = "udp6"
		zone := strconv.Itoa(iface.Index)
		group = net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353, Zone: zone}
		if source.IsLinkLocalUnicast() {
			host += "%" + zone
		}
	}
	var conn net.PacketConn
	var err error
	if multicast {
		conn, err = listenMDNSGroup(iface, group)
	} else {
		conn, err = (&net.ListenConfig{Control: lanSocketControl(iface.Name)}).ListenPacket(ctx, network, net.JoinHostPort(host, port))
	}
	if err != nil {
		return nil, err
	}
	socket := &lanMDNSSocket{conn: conn, group: &group}
	if v6 {
		err = socket.configureIPv6(iface, source, multicast)
	} else {
		err = socket.configureIPv4(iface, source, multicast)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return socket, nil
}

func (s *lanMDNSSocket) configureIPv4(iface *net.Interface, source net.IP, multicast bool) error {
	packet := ipv4.NewPacketConn(s.conn)
	if err := packet.SetControlMessage(ipv4.FlagInterface, true); err != nil {
		return err
	}
	if err := packet.SetMulticastTTL(255); err != nil {
		return err
	}
	if err := packet.SetTTL(255); err != nil {
		return err
	}
	if multicast {
		if err := packet.JoinGroup(iface, s.group); err != nil {
			return err
		}
	}
	s.read = func(buf []byte) (int, int, net.Addr, error) {
		n, cm, src, err := packet.ReadFrom(buf)
		if cm == nil {
			return n, 0, src, err
		}
		return n, cm.IfIndex, src, err
	}
	s.write = func(buf []byte, dst net.Addr) error {
		_, err := packet.WriteTo(buf, &ipv4.ControlMessage{IfIndex: iface.Index, Src: source}, dst)
		return err
	}
	return nil
}

func (s *lanMDNSSocket) configureIPv6(iface *net.Interface, source net.IP, multicast bool) error {
	packet := ipv6.NewPacketConn(s.conn)
	if err := packet.SetControlMessage(ipv6.FlagInterface, true); err != nil {
		return err
	}
	if err := packet.SetMulticastHopLimit(255); err != nil {
		return err
	}
	if err := packet.SetHopLimit(255); err != nil {
		return err
	}
	if multicast {
		if err := packet.JoinGroup(iface, s.group); err != nil {
			return err
		}
	}
	s.read = func(buf []byte) (int, int, net.Addr, error) {
		n, cm, src, err := packet.ReadFrom(buf)
		if cm == nil {
			return n, 0, src, err
		}
		return n, cm.IfIndex, src, err
	}
	s.write = func(buf []byte, dst net.Addr) error {
		udp := *dst.(*net.UDPAddr)
		if udp.IP.IsLinkLocalUnicast() {
			// net's interface-name cache is process-wide, including sockets
			// opened while temporarily inside an app network namespace.
			udp.Zone = s.group.Zone
		}
		_, err := packet.WriteTo(buf, &ipv6.ControlMessage{IfIndex: iface.Index, Src: source}, &udp)
		return err
	}
	return nil
}

// listenMDNSGroup binds the mDNS group itself rather than the wildcard, so
// unicast to this host still reaches the host's own responder. The net
// package would turn a multicast bind address into the wildcard.
func listenMDNSGroup(iface *net.Interface, group net.UDPAddr) (net.PacketConn, error) {
	family := unix.AF_INET6
	var bind unix.Sockaddr
	if ip4 := group.IP.To4(); ip4 != nil {
		family, bind = unix.AF_INET, &unix.SockaddrInet4{Port: group.Port, Addr: [4]byte(ip4)}
	} else {
		bind = &unix.SockaddrInet6{Port: group.Port, ZoneId: uint32(iface.Index), Addr: [16]byte(group.IP.To16())}
	}
	fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.IPPROTO_UDP)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "mdns-"+iface.Name)
	defer file.Close()
	if family == unix.AF_INET6 {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
	}
	for _, opt := range []int{unix.SO_REUSEADDR, unix.SO_REUSEPORT} {
		if err == nil {
			err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, 1)
		}
	}
	if err == nil {
		err = unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface.Name)
	}
	if err == nil {
		err = unix.Bind(fd, bind)
	}
	if err != nil {
		return nil, os.NewSyscallError("listen mDNS group", err)
	}
	return net.FilePacketConn(file)
}
