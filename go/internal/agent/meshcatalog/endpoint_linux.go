//go:build linux

package meshcatalog

import (
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

const endpointFlowLimit = 128

var endpointUDPIdle = 30 * time.Second

// OpenEndpoint forwards one TCP or UDP endpoint to an already selected target.
// The optional namespace owns the listening socket. Upstream traffic uses the
// agent's network, with the supplied dialer fixing its destination.
func OpenEndpoint(protocol, address string, namespace ns.NetNS, dial func(context.Context) (net.Conn, error)) (func(), error) {
	return OpenFilteredEndpoint(protocol, address, namespace, dial, nil)
}

// OpenFilteredEndpoint is OpenEndpoint that relays only the connections and
// flows admit accepts, given their local address and the interface they
// arrived on. A nil admit accepts everything.
func OpenFilteredEndpoint(protocol, address string, namespace ns.NetNS, dial func(context.Context) (net.Conn, error), admit func(local netip.Addr, ifindex int) bool) (func(), error) {
	var listener net.Listener
	var packet *net.UDPConn
	open := func(ns.NetNS) (err error) {
		if strings.HasPrefix(protocol, "udp") {
			packet, err = openRelayUDPSocket(protocol, address)
		} else if admit != nil {
			listener, err = (&net.ListenConfig{Control: recordTCPIngress}).Listen(context.Background(), protocol, address)
		} else {
			listener, err = net.Listen(protocol, address)
		}
		return err
	}
	var err error
	if namespace == nil {
		err = open(nil)
	} else {
		err = namespace.Do(open)
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if packet != nil {
			relayUDP(ctx, packet, dial, admit)
		} else {
			relayTCP(ctx, listener, dial, admit)
		}
	}()
	return func() {
		cancel()
		if packet != nil {
			_ = packet.Close()
		} else {
			_ = listener.Close()
		}
		<-done
	}, nil
}

func relayTCP(ctx context.Context, listener net.Listener, dial func(context.Context) (net.Conn, error), admit func(local netip.Addr, ifindex int) bool) {
	var flows sync.WaitGroup
	defer flows.Wait()
	slots := make(chan struct{}, endpointFlowLimit)
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		if admit != nil && !admitTCP(client, admit) {
			_ = client.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = client.Close()
			continue
		}
		flows.Add(1)
		go func() {
			defer flows.Done()
			defer func() { <-slots }()
			defer client.Close()
			upstream, err := dial(ctx)
			if err != nil {
				return
			}
			defer upstream.Close()
			stop := context.AfterFunc(ctx, func() { _ = client.Close(); _ = upstream.Close() })
			defer stop()
			var copying sync.WaitGroup
			copying.Go(func() {
				_, _ = io.Copy(upstream, client)
				closeWrite(upstream)
			})
			_, _ = io.Copy(client, upstream)
			closeWrite(client)
			copying.Wait()
		}()
	}
}

func admitTCP(client net.Conn, admit func(local netip.Addr, ifindex int) bool) bool {
	local, ok := client.LocalAddr().(*net.TCPAddr)
	if !ok {
		return false
	}
	return admit(local.AddrPort().Addr(), tcpIngress(client))
}

// recordTCPIngress makes accepted connections keep the interface their SYN
// arrived on, which tcpIngress reads back.
func recordTCPIngress(_, _ string, raw syscall.RawConn) error {
	var inner error
	if err := raw.Control(func(fd uintptr) {
		domain, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DOMAIN)
		switch {
		case err != nil:
			inner = err
		case domain == unix.AF_INET6:
			inner = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_RECVPKTINFO, 1)
		default:
			inner = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_PKTINFO, 1)
		}
	}); err != nil {
		return err
	}
	return inner
}

// tcpIngress is the index of the interface an accepted connection arrived
// on, or 0 when it cannot be read.
func tcpIngress(conn net.Conn) int {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return 0
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0
	}
	index := 0
	_ = raw.Control(func(fd uintptr) {
		domain, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DOMAIN)
		if err != nil {
			return
		}
		level, option := unix.IPPROTO_IP, unix.IP_PKTOPTIONS
		if domain == unix.AF_INET6 {
			level, option = unix.IPPROTO_IPV6, unix.IPV6_2292PKTOPTIONS
		}
		buf := make([]byte, 256)
		size := uint32(len(buf))
		if _, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, uintptr(level), uintptr(option),
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0); errno != 0 {
			return
		}
		messages, err := unix.ParseSocketControlMessage(buf[:size])
		if err != nil {
			return
		}
		for _, m := range messages {
			switch {
			case m.Header.Level == unix.IPPROTO_IP && m.Header.Type == unix.IP_PKTINFO && len(m.Data) >= unix.SizeofInet4Pktinfo:
				index = int((*unix.Inet4Pktinfo)(unsafe.Pointer(&m.Data[0])).Ifindex)
			case m.Header.Level == unix.IPPROTO_IPV6 && m.Header.Type == unix.IPV6_PKTINFO && len(m.Data) >= unix.SizeofInet6Pktinfo:
				index = int((*unix.Inet6Pktinfo)(unsafe.Pointer(&m.Data[0])).Ifindex)
			}
		}
	})
	return index
}

func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite()
	}
}

func openRelayUDPSocket(protocol, address string) (*net.UDPConn, error) {
	addr, err := net.ResolveUDPAddr(protocol, address)
	if err != nil {
		return nil, err
	}
	socket, err := net.ListenUDP(protocol, addr)
	if err != nil {
		return nil, err
	}
	local := socket.LocalAddr().(*net.UDPAddr).IP
	// A dual-stack wildcard receives IPv4 and IPv6 control messages.
	if local.To4() != nil || local.IsUnspecified() && protocol != "udp6" {
		err = ipv4.NewPacketConn(socket).SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true)
	}
	if err == nil && local.To4() == nil {
		err = ipv6.NewPacketConn(socket).SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true)
	}
	if err != nil {
		_ = socket.Close()
		return nil, err
	}
	return socket, nil
}

type udpEndpointFlow struct {
	peer    netip.AddrPort
	local   netip.Addr
	ifindex int
}

func relayUDPFlow(peer netip.AddrPort, control []byte) udpEndpointFlow {
	remote := peer.Addr().Unmap()
	if remote.Is4() {
		var cm ipv4.ControlMessage
		_ = cm.Parse(control)
		local, _ := netip.AddrFromSlice(cm.Dst)
		return udpEndpointFlow{netip.AddrPortFrom(remote, peer.Port()), local.Unmap(), cm.IfIndex}
	}
	var cm ipv6.ControlMessage
	_ = cm.Parse(control)
	if remote.IsLinkLocalUnicast() && cm.IfIndex != 0 {
		remote = remote.WithZone(strconv.Itoa(cm.IfIndex))
	}
	local, _ := netip.AddrFromSlice(cm.Dst)
	return udpEndpointFlow{netip.AddrPortFrom(remote, peer.Port()), local, cm.IfIndex}
}

// Reply from the exact address the client used. A wildcard listener on a
// multi-address host can otherwise reply from another address on the link.
func (f udpEndpointFlow) replyControl() []byte {
	if f.local.Is4() {
		return (&ipv4.ControlMessage{Src: net.IP(f.local.AsSlice()), IfIndex: f.ifindex}).Marshal()
	}
	return (&ipv6.ControlMessage{Src: net.IP(f.local.AsSlice()), IfIndex: f.ifindex}).Marshal()
}

func relayUDP(ctx context.Context, socket *net.UDPConn, dial func(context.Context) (net.Conn, error), admit func(local netip.Addr, ifindex int) bool) {
	var mu sync.Mutex
	var readers sync.WaitGroup
	flows := make(map[udpEndpointFlow]net.Conn)
	defer func() {
		mu.Lock()
		for _, flow := range flows {
			_ = flow.Close()
		}
		mu.Unlock()
		readers.Wait()
	}()
	packet := make([]byte, 65536)
	control := make([]byte, 128)
	for {
		n, controlSize, flags, remote, err := socket.ReadMsgUDPAddrPort(packet, control)
		if err != nil {
			return
		}
		if flags&unix.MSG_CTRUNC != 0 {
			continue
		}
		peer := relayUDPFlow(remote, control[:controlSize])
		if !peer.local.IsValid() || peer.local.IsMulticast() {
			continue
		}
		mu.Lock()
		flow := flows[peer]
		room := len(flows) < endpointFlowLimit
		mu.Unlock()
		if flow == nil {
			if !room || admit != nil && !admit(peer.local, peer.ifindex) {
				continue
			}
			flow, err = dial(ctx)
			if err != nil {
				continue
			}
			mu.Lock()
			flows[peer] = flow
			mu.Unlock()
			replyControl := peer.replyControl()
			readers.Go(func() {
				defer func() {
					mu.Lock()
					delete(flows, peer)
					mu.Unlock()
					_ = flow.Close()
				}()
				reply := make([]byte, 65536)
				for {
					n, err := flow.Read(reply)
					if err != nil {
						return
					}
					// Idle means silent both ways: one-way streams keep the flow.
					_ = flow.SetReadDeadline(time.Now().Add(endpointUDPIdle))
					_, _, _ = socket.WriteMsgUDPAddrPort(reply[:n], replyControl, peer.peer)
				}
			})
		}
		_ = flow.SetReadDeadline(time.Now().Add(endpointUDPIdle))
		_ = flow.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = flow.Write(packet[:n])
	}
}
