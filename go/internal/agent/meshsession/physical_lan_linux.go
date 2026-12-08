//go:build linux

package meshsession

import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/vishvananda/netlink"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

type lanBinding struct {
	iface   string
	address netip.Addr
}

func (b lanBinding) control(_, _ string, raw syscall.RawConn) error {
	var sockErr error
	err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, b.iface)
		if sockErr == nil {
			sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DONTROUTE, 1)
		}
	})
	if err != nil {
		return err
	}
	return sockErr
}

func scopedLANAddress(addr netip.Addr, iface string) netip.Addr {
	addr = addr.Unmap()
	if addr.Is6() && addr.IsLinkLocalUnicast() {
		return addr.WithZone(iface)
	}
	return addr
}

func lanRoute(endpoint netip.AddrPort) (lanBinding, netip.AddrPort, error) {
	ip := endpoint.Addr()
	opts := &netlink.RouteGetOptions{Oif: ip.Zone()}
	routes, err := netlink.RouteGetWithOptions(net.IP(ip.AsSlice()), opts)
	if err != nil {
		return lanBinding{}, endpoint, err
	}
	for _, r := range routes {
		iface, err := net.InterfaceByIndex(r.LinkIndex)
		src, ok := netip.AddrFromSlice(r.Src)
		if err != nil || !ok || len(r.Gw) != 0 || !localmesh.IsPhysicalLANInterface(iface.Name) {
			continue
		}
		return lanBinding{iface.Name, scopedLANAddress(src, iface.Name)}, netip.AddrPortFrom(scopedLANAddress(ip, iface.Name), endpoint.Port()), nil
	}
	return lanBinding{}, endpoint, ErrNoRoute
}

func NewPhysicalLANClient(credentials *localmesh.Credentials, messages *udpmessage.Manager) (*Client, error) {
	c, err := NewClient(credentials, messages)
	if err != nil {
		return nil, err
	}
	c.tcpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dst, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, err
		}
		b, dst, err := lanRoute(dst)
		if err != nil {
			return nil, err
		}
		d := net.Dialer{Control: b.control, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(b.address, 0))}
		return d.DialContext(ctx, network, dst.String())
	}
	c.dial = func(ctx context.Context, dst netip.AddrPort, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
		b, dst, err := lanRoute(dst)
		if err != nil {
			return nil, err
		}
		lc := net.ListenConfig{Control: b.control}
		packets, err := lc.ListenPacket(ctx, "udp", netip.AddrPortFrom(b.address, 0).String())
		if err != nil {
			return nil, err
		}
		return dialPacketQUIC(ctx, packets, dst, tlsConfig, config)
	}
	return c, nil
}

func physicalLANBindings() ([]lanBinding, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var result []lanBinding
	for _, iface := range ifaces {
		if iface.Flags&(net.FlagUp|net.FlagRunning) != net.FlagUp|net.FlagRunning || !localmesh.IsPhysicalLANInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			addr := prefix.Addr()
			if addr.IsGlobalUnicast() || addr.IsLinkLocalUnicast() {
				result = append(result, lanBinding{iface.Name, scopedLANAddress(addr, iface.Name)})
			}
		}
	}
	return result, nil
}

type lanListener struct {
	lanBinding
	udp bool
}

func (k lanListener) serve(ctx context.Context, credentials *localmesh.Credentials, ingress Authorizer, messages *udpmessage.Manager) error {
	s, err := NewServer(credentials, ingress, messages)
	if err != nil {
		return err
	}
	defer s.Close()
	lc := net.ListenConfig{Control: k.control}
	if k.udp {
		packets, err := lc.ListenPacket(ctx, "udp", netip.AddrPortFrom(k.address, Port).String())
		if err != nil {
			return err
		}
		return s.serveQUIC(ctx, packets)
	}
	listener, err := lc.Listen(ctx, "tcp", netip.AddrPortFrom(k.address, TLSPort).String())
	if err != nil {
		return err
	}
	return s.ServeTLS(ctx, listener)
}

// Keep physical sockets pinned to their ingress interface. The overlay listeners
// retain their stable mesh address and can follow Babel across changing links.
func ServePhysicalLAN(ctx context.Context, credentials *localmesh.Credentials, ingress Authorizer, messages *udpmessage.Manager, enabled func() bool, logger *zap.Logger) {

	type worker struct {
		stop context.CancelFunc
		done chan struct{}
	}
	active := map[lanListener]worker{}
	var wg sync.WaitGroup
	defer func() {
		for _, w := range active {
			w.stop()
		}
		wg.Wait()
	}()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		var bindings []lanBinding
		if enabled() {
			var err error
			bindings, err = physicalLANBindings()
			if err != nil {
				logger.Debug("enumerating physical LAN listeners", zap.Error(err))
			}
		}
		want := map[lanListener]bool{}
		for _, b := range bindings {
			for _, udp := range []bool{false, true} {
				k := lanListener{b, udp}
				want[k] = true
				if w, ok := active[k]; ok {
					select {
					case <-w.done:
						w.stop()
					default:
						continue
					}
				}
				life, stop := context.WithCancel(ctx)
				w := worker{stop, make(chan struct{})}
				active[k] = w
				wg.Go(func() {
					defer close(w.done)
					err := k.serve(life, credentials, ingress, messages)
					if err != nil && life.Err() == nil {
						logger.Warn("physical LAN app listener unavailable", zap.String("interface", b.iface), zap.String("address", b.address.String()), zap.Bool("udp", udp), zap.Error(err))
					}
				})
			}
		}
		for k, w := range active {
			if !want[k] {
				w.stop()
				delete(active, k)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
