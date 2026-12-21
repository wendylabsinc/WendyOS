//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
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

// listenAddress is the address a listener for bind actually uses.
func (p *hostPorts) listenAddress(bind string) (netip.Addr, error) {
	address, err := appconfig.HostBindAddress(bind)
	if err != nil {
		return netip.Addr{}, err
	}
	if p.loopbackOnly {
		if address.Is6() && !address.IsUnspecified() {
			return netip.IPv6Loopback(), nil
		}
		return netip.AddrFrom4([4]byte{127, 0, 0, 1}), nil
	}
	if zone := address.Zone(); zone != "" {
		if iface, err := net.InterfaceByName(zone); err == nil {
			address = address.WithZone(strconv.Itoa(iface.Index))
		}
	}
	return address, nil
}

func listenNetwork(protocol string, address netip.Addr) string {
	if address.Is4() {
		return protocol + "4"
	}
	if !address.IsUnspecified() {
		return protocol + "6"
	}
	return protocol
}

// ipv6Unavailable means a dual-stack wildcard must fall back to IPv4.
func ipv6Unavailable(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)
}

// free reports whether a listener for bind and port could open now.
func (p *hostPorts) free(protocol, bind string, port uint16) error {
	address, err := p.listenAddress(bind)
	if err != nil {
		return err
	}
	try := func(network, host string) error {
		addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
		if protocol == "udp" {
			conn, err := net.ListenPacket(network, addr)
			if err == nil {
				_ = conn.Close()
			}
			return err
		}
		listener, err := net.Listen(network, addr)
		if err == nil {
			_ = listener.Close()
		}
		return err
	}
	err = try(listenNetwork(protocol, address), address.String())
	if address.Is6() && address.IsUnspecified() && ipv6Unavailable(err) {
		err = try(protocol+"4", "0.0.0.0")
	}
	return err
}

// held lists the protocol and port of every listener.
func (p *hostPorts) held() []hostPortKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make([]hostPortKey, 0, len(p.entries))
	for key := range p.entries {
		keys = append(keys, hostPortKey{protocol: key.protocol, port: key.port})
	}
	return keys
}

func (p *hostPorts) acquire(protocol, bind string, port uint16, ip string, container uint16) (func(), string, error) {
	lan := bind == "" && !p.loopbackOnly
	address, err := p.listenAddress(bind)
	if err != nil {
		return nil, "", err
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
		close, err := open(listenNetwork(protocol, address), bind)
		if address.Is6() && address.IsUnspecified() && ipv6Unavailable(err) {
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

// CheckHostPorts reports whether an app's host-exposed ports can listen, so
// a deploy that cannot start is refused before the running version is
// replaced. The app's own listeners count as free.
func (m *meshCatalogManager) CheckHostPorts(appID string, ports []appconfig.PortMapping) error {
	m.mu.Lock()
	probe := hostPorts{loopbackOnly: m.localOnly}
	holders := map[hostPortKey][]string{}
	for _, app := range m.apps {
		for _, key := range app.hostPorts.held() {
			holders[key] = append(holders[key], app.appID)
		}
	}
	m.mu.Unlock()
	for _, port := range ports {
		if port.Scope()&appconfig.DiscoveryHost == 0 {
			continue
		}
		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}
		owners := holders[hostPortKey{protocol: protocol, port: port.Host}]
		if slices.Contains(owners, appID) {
			continue
		}
		if err := probe.free(protocol, port.BindAddress, port.Host); err != nil {
			if len(owners) > 0 {
				return fmt.Errorf("host %s port %d is already used by app %s", protocol, port.Host, owners[0])
			}
			return fmt.Errorf("host %s port %d is unavailable: %w", protocol, port.Host, err)
		}
	}
	return nil
}
