package meshingress

import (
	"net"
	"net/netip"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func allowsScope(granted, requested appconfig.DiscoveryScope) bool {
	return granted&requested != 0
}

// ClaimPort installs a standing grant for a published endpoint.
func (r *Registry) ClaimPort(owner, appID, ip string, external, container uint16, udp bool, scope appconfig.DiscoveryScope) error {
	scope &= appconfig.DiscoveryPeers
	if scope == 0 {
		return ErrPortDenied
	}
	if udp {
		return r.claimUDPForApp(owner, appID, external, ip, container, scope, false)
	}
	return r.claimForApp(owner, appID, external, ip, container, scope, false)
}

// SetDiscoveryPort updates the live discovery grant independently of standing access.
func (r *Registry) SetDiscoveryPort(owner, appID, ip string, hostPort, containerPort uint16, udp bool, scope appconfig.DiscoveryScope) error {
	scope &= appconfig.DiscoveryPeers
	if scope == 0 {
		r.removeDiscoveryPort(owner, hostPort, udp)
		return nil
	}
	if udp {
		return r.claimUDPForApp(owner, appID, hostPort, ip, containerPort, scope, true)
	}
	if err := r.claimForApp(owner, appID, hostPort, ip, containerPort, scope, true); err != nil {
		return err
	}
	r.closeRetiredDiscoveryFlows(owner, hostPort)
	return nil
}

func (r *Registry) removeDiscoveryPort(owner string, port uint16, udp bool) {
	r.mu.Lock()
	if udp {
		if r.udpByPort[port] == owner && r.udpDiscovery[port] != 0 {
			close(r.udpDoneByPort[port])
			delete(r.udpDiscovery, port)
			if r.udpStatic[port] == 0 {
				delete(r.udpDoneByPort, port)
				delete(r.udpByPort, port)
				delete(r.udpTargets, port)
				delete(r.udpAppByPort, port)
				delete(r.udpTokenByPort, port)
				delete(r.udpByOwner[owner], port)
			} else {
				r.udpNext++
				r.udpTokenByPort[port] = r.udpNext
				r.udpDoneByPort[port] = make(chan struct{})
			}
		}
		r.mu.Unlock()
		return
	}
	if r.byPort[port] == owner && r.tcpDiscovery[port] != 0 {
		delete(r.tcpDiscovery, port)
		if r.tcpStatic[port] == 0 {
			delete(r.byPort, port)
			delete(r.targets, port)
			delete(r.appByPort, port)
			delete(r.byOwner[owner], port)
		}
	}
	r.mu.Unlock()
	r.closeRetiredDiscoveryFlows(owner, port)
}

func (r *Registry) closeRetiredDiscoveryFlows(owner string, port uint16) {
	r.mu.RLock()
	r.flowMu.Lock()
	var flows []*authorizedConn
	for flow := range r.tcpByOwner[owner] {
		if flow.port == port && (r.byPort[port] != owner || !allowsScope(r.tcpStatic[port]|r.tcpDiscovery[port], flow.scope)) {
			flows = append(flows, flow)
		}
	}
	r.flowMu.Unlock()
	r.mu.RUnlock()
	for _, flow := range flows {
		_ = flow.Close()
	}
}

type scopedIngress struct {
	registry *Registry
	scope    appconfig.DiscoveryScope
}

func (r *Registry) CloudIngress() scopedIngress {
	return scopedIngress{registry: r, scope: appconfig.DiscoveryCloud}
}

func (a scopedIngress) DialAuthorized(port uint16, dial func(string) (net.Conn, error)) (net.Conn, error) {
	return a.registry.dialAuthorized(port, a.scope, dial)
}

func (a scopedIngress) UDPToken(port uint16) uint64 {
	return a.registry.udpToken(port, a.scope)
}

func (a scopedIngress) UDPDone(port uint16, token uint64) <-chan struct{} {
	return a.registry.UDPDone(port, token)
}

func (a scopedIngress) WithAuthorizedUDPToken(port uint16, token uint64, send func(netip.AddrPort) error) error {
	return a.registry.withAuthorizedUDPToken(port, token, a.scope, send)
}
