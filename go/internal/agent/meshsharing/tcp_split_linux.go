//go:build linux

package meshsharing

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const maxSplitConnections = 32

// splitTCPOrigin keeps the prototype limited to one explicitly chosen HTTPS
// origin. Remaining packets continue through the existing forwarding policy.
func splitTCPOrigin(raw string) netip.Addr {
	address, err := netip.ParseAddr(raw)
	if err != nil || !address.Is4() || !address.IsGlobalUnicast() || address.IsPrivate() {
		return netip.Addr{}
	}
	for _, network := range forbiddenTunnel4 {
		if netip.MustParsePrefix(network).Contains(address) {
			return netip.Addr{}
		}
	}
	return address
}

type leaseTCPRelay struct {
	listener *net.TCPListener
	cancel   context.CancelFunc
	done     chan struct{}
}

func (r *leaseTCPRelay) close() {
	r.cancel()
	_ = r.listener.Close()
	<-r.done
}

func serveLeaseTCP(listener *net.TCPListener, borrower netip.Addr, dial func(context.Context) (net.Conn, error)) *leaseTCPRelay {
	ctx, cancel := context.WithCancel(context.Background())
	r := &leaseTCPRelay{listener: listener, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		var workers sync.WaitGroup
		defer workers.Wait()
		defer cancel()
		slots := make(chan struct{}, maxSplitConnections)
		for {
			client, err := listener.AcceptTCP()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				timer := time.NewTimer(50 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					continue
				}
			}
			if client.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap() != borrower {
				_ = client.Close()
				continue
			}
			select {
			case slots <- struct{}{}:
				workers.Go(func() {
					defer func() { <-slots }()
					forwardLeaseTCP(ctx, client, dial)
				})
			default:
				_ = client.Close()
			}
		}
	}()
	return r
}

func forwardLeaseTCP(ctx context.Context, client *net.TCPConn, dial func(context.Context) (net.Conn, error)) {
	defer client.Close()
	origin, err := dial(ctx)
	if err != nil {
		return
	}
	defer origin.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = origin.Close()
	})
	defer stop()
	send := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			_ = src.Close()
			return
		}
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	var upload sync.WaitGroup
	upload.Go(func() { send(origin, client) })
	send(client, origin)
	upload.Wait()
}

func installLeaseTCPSplit(ctx context.Context, tunnel, uplink string, borrower, origin netip.Addr) (*leaseTCPRelay, []internetRule, error) {
	link, err := netlink.LinkByName(uplink)
	if err != nil {
		return nil, nil, err
	}
	routes, err := netlink.RouteGetWithOptions(net.IP(origin.AsSlice()), &netlink.RouteGetOptions{Oif: uplink})
	if err != nil {
		return nil, nil, err
	}
	if len(routes) != 1 || routes[0].LinkIndex != link.Attrs().Index || routes[0].Type != unix.RTN_UNICAST {
		return nil, nil, errors.New("split TCP origin must route through the shared interface")
	}
	source, valid := netip.AddrFromSlice(routes[0].Src)
	if !valid || !source.Unmap().Is4() || !source.IsGlobalUnicast() {
		return nil, nil, errors.New("split TCP requires an IPv4 source on the shared interface")
	}
	source = source.Unmap()
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, 0)))
	if err != nil {
		return nil, nil, err
	}
	local := listener.Addr().(*net.TCPAddr).AddrPort()
	port := strconv.Itoa(int(local.Port()))
	var rules []internetRule
	// Install the listener's catch-all drop first. Only an exact lease and
	// DNATed original destination are then admitted to this ephemeral port.
	add := func(table, chain string, args ...string) {
		if err == nil {
			err = addInternetRule(ctx, &rules, "iptables", table, chain, args...)
		}
	}
	add("filter", "INPUT", "-d", source.String(), "-p", "tcp", "--dport", port, "-j", "DROP")
	add("filter", "INPUT", "-i", tunnel, "-s", borrower.String(), "-d", source.String(), "-p", "tcp", "--dport", port,
		"-m", "conntrack", "--ctstate", "DNAT", "--ctorigdst", origin.String(), "--ctorigdstport", "443", "-j", "ACCEPT")
	add("nat", "PREROUTING", "-i", tunnel, "-s", borrower.String(), "-d", origin.String(), "-p", "tcp", "--dport", "443",
		"-j", "DNAT", "--to-destination", local.String())
	if err != nil {
		_ = listener.Close()
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanupErr := removeInternetRules(cleanup, &rules)
		return nil, rules, errors.Join(err, cleanupErr)
	}

	dialer := net.Dialer{Timeout: 8 * time.Second, Control: bindDevice(uplink), LocalAddr: &net.TCPAddr{IP: net.IP(source.AsSlice())}}
	remote := netip.AddrPortFrom(origin, 443).String()
	return serveLeaseTCP(listener, borrower, func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", remote)
	}), rules, nil
}
