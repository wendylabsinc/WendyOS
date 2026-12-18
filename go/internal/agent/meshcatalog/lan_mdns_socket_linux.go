//go:build linux

package meshcatalog

import (
	"context"
	"net"
	"strconv"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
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
	if multicast {
		port, host = "5353", ""
	}
	conn, err := (&net.ListenConfig{Control: lanSocketControl(iface.Name)}).ListenPacket(ctx, network, net.JoinHostPort(host, port))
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
