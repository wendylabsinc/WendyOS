//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// hostLANAdmission admits only physical LAN clients; one cache serves every
// listener. Replaced in tests.
var hostLANAdmission = meshcatalog.PhysicalLANAdmission()

type hostPortKey struct {
	protocol, bind string
	port           uint16
	// lan marks an omitted bindAddress: [::] that admits only clients on the
	// physical LAN and the host itself, not apps or Wendy Net peers.
	lan bool
}

type hostPort struct {
	target, bind string
	count        int
	close        func()
}

type hostPorts struct {
	mu      sync.Mutex
	entries map[hostPortKey]*hostPort
	// loopbackOnly keeps listeners on this machine for local network access.
	loopbackOnly bool
}

func (p *hostPorts) acquire(protocol, bind string, port uint16, ip string, container uint16) (func(), string, error) {
	lan := bind == "" && !p.loopbackOnly
	address, err := appconfig.HostBindAddress(bind)
	if err != nil {
		return nil, "", err
	}
	if p.loopbackOnly {
		if address.Is6() && !address.IsUnspecified() {
			address = netip.IPv6Loopback()
		} else {
			address = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		}
	}
	if zone := address.Zone(); zone != "" {
		if iface, err := net.InterfaceByName(zone); err == nil {
			address = address.WithZone(strconv.Itoa(iface.Index))
		}
	}
	bind = address.String()
	key := hostPortKey{protocol, bind, port, lan}
	target := net.JoinHostPort(ip, strconv.Itoa(int(container)))
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entries[key]
	if entry == nil {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		var admit func(local netip.Addr, ifindex int) bool
		if lan {
			admit = hostLANAdmission
		}
		open := func(network, host string) (func(), error) {
			return meshcatalog.OpenFilteredEndpoint(network, net.JoinHostPort(host, strconv.Itoa(int(port))), nil,
				func(ctx context.Context) (net.Conn, error) { return dialer.DialContext(ctx, protocol, target) }, admit)
		}
		network := protocol
		if address.Is4() {
			network += "4"
		} else if !address.IsUnspecified() {
			network += "6"
		}
		close, err := open(network, bind)
		if address.Is6() && address.IsUnspecified() &&
			(errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)) {
			bind = "0.0.0.0"
			close, err = open(protocol+"4", bind)
		}
		if err != nil {
			return nil, "", fmt.Errorf("publish host %s port %d: %w", protocol, port, err)
		}
		entry = &hostPort{target: target, bind: bind, close: close}
		if p.entries == nil {
			p.entries = make(map[hostPortKey]*hostPort)
		}
		p.entries[key] = entry
	} else if entry.target != target {
		return nil, "", fmt.Errorf("host %s port %d has a different container endpoint", protocol, port)
	}
	entry.count++
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		entry.count--
		if entry.count == 0 {
			entry.close()
			delete(p.entries, key)
		}
	}), entry.bind, nil
}
