//go:build linux

package meshsession

import (
	"context"
	"crypto/tls"
	"errors"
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

// errLANLinkIdle marks a physical link that cannot carry traffic right now.
var errLANLinkIdle = errors.New("physical LAN link idle")

const lanPollInterval = 5 * time.Second

// A Wi-Fi eligibility check runs iw twice. Dials reuse a recent answer, which
// the listener poll keeps current, instead of checking on every connection.
type lanLinkCache struct {
	ttl   time.Duration
	now   func() time.Time
	check func(context.Context, string) (bool, error)
	mu    sync.Mutex
	seen  map[string]lanLinkAnswer
}

type lanLinkAnswer struct {
	eligible bool
	at       time.Time
}

var physicalLinks = lanLinkCache{ttl: 2 * lanPollInterval, now: time.Now, check: localmesh.IsPhysicalLANInterface}

func (c *lanLinkCache) eligible(ctx context.Context, name string) (bool, error) {
	c.mu.Lock()
	answer, ok := c.seen[name]
	c.mu.Unlock()
	if ok && c.now().Sub(answer.at) < c.ttl {
		return answer.eligible, nil
	}
	eligible, err := c.check(ctx, name)
	if err != nil {
		return false, err
	}
	c.store(name, eligible)
	return eligible, nil
}

func (c *lanLinkCache) store(name string, eligible bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]lanLinkAnswer)
	}
	c.seen[name] = lanLinkAnswer{eligible, c.now()}
}

type lanBinding struct {
	iface   string
	index   int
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

func lanRoute(ctx context.Context, endpoint netip.AddrPort) (lanBinding, netip.AddrPort, error) {
	ip := endpoint.Addr()
	opts := &netlink.RouteGetOptions{Oif: ip.Zone()}
	routes, err := netlink.RouteGetWithOptions(net.IP(ip.AsSlice()), opts)
	if err != nil {
		return lanBinding{}, endpoint, err
	}
	for _, r := range routes {
		iface, err := net.InterfaceByIndex(r.LinkIndex)
		src, ok := netip.AddrFromSlice(r.Src)
		if err != nil || !ok || len(r.Gw) != 0 {
			continue
		}
		if eligible, err := physicalLinks.eligible(ctx, iface.Name); err != nil || !eligible {
			continue
		}
		return lanBinding{iface.Name, iface.Index, scopedLANAddress(src, iface.Name)}, netip.AddrPortFrom(scopedLANAddress(ip, iface.Name), endpoint.Port()), nil
	}
	return lanBinding{}, endpoint, ErrNoRoute
}

func NewPhysicalLANClient(credentials *localmesh.Credentials, messages *udpmessage.Manager) (*Client, error) {
	c, err := newClient(credentials, true, messages)
	if err != nil {
		return nil, err
	}
	c.tcpDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dst, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, err
		}
		b, dst, err := lanRoute(ctx, dst)
		if err != nil {
			return nil, err
		}
		d := net.Dialer{Control: b.control, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(b.address, 0))}
		return d.DialContext(ctx, network, dst.String())
	}
	c.dial = func(ctx context.Context, dst netip.AddrPort, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
		b, dst, err := lanRoute(ctx, dst)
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

// An inconclusive poll preserves last-known bindings for that interface only.
// A link that is up but idle, such as Wi-Fi between access points, keeps its
// bindings for one poll. Confirmed link/address removal and explicit
// disablement still retire sessions.
type lanBindings map[lanBinding]bool // true when this poll confirmed the binding

func (previous lanBindings) refresh(ctx context.Context, ifaces []net.Interface, observe func(context.Context, net.Interface) ([]netip.Addr, error)) lanBindings {
	next := lanBindings{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		var addrs []netip.Addr
		err := errLANLinkIdle
		if iface.Flags&net.FlagRunning != 0 {
			addrs, err = observe(ctx, iface)
		}
		if err != nil {
			idle := errors.Is(err, errLANLinkIdle)
			for b, confirmed := range previous {
				if b.index == iface.Index && b.iface == iface.Name && (confirmed || !idle) {
					next[b] = false
				}
			}
			continue
		}
		for _, addr := range addrs {
			next[lanBinding{iface.Name, iface.Index, scopedLANAddress(addr, iface.Name)}] = true
		}
	}
	return next
}

func physicalLANAddresses(ctx context.Context, iface net.Interface) ([]netip.Addr, error) {
	physical, ready, err := localmesh.PhysicalLANLink(ctx, iface.Name)
	if err != nil {
		return nil, err
	}
	physicalLinks.store(iface.Name, physical && ready)
	if !physical {
		return nil, nil
	}
	if !ready {
		return nil, errLANLinkIdle
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	var result []netip.Addr
	for _, a := range addrs {
		prefix, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, err
		}
		addr := prefix.Addr()
		if addr.IsGlobalUnicast() || addr.IsLinkLocalUnicast() {
			result = append(result, addr)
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
	tick := time.NewTicker(lanPollInterval)
	defer tick.Stop()
	var bindings lanBindings
	for ctx.Err() == nil {
		if !enabled() {
			bindings = nil
		} else if ifaces, err := net.Interfaces(); err == nil {
			bindings = bindings.refresh(ctx, ifaces, physicalLANAddresses)
		} else {
			logger.Debug("enumerating physical LAN listeners", zap.Error(err))
			for b := range bindings {
				bindings[b] = false
			}
		}
		want := map[lanListener]bool{}
		for b, confirmed := range bindings {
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
				if !confirmed {
					continue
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
