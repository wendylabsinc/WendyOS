// Package lanprobe resolves discovered devices through authenticated agent routes.
package lanprobe

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"strings"
)

// AgentPort derives the plaintext gRPC port to dial for a LAN device,
// undoing the mTLS-port offset baked into a provisioned device's advertisement
// (connectWithAutoTLS adds it back). Shared by AgentAddresses and
// lanDialCandidates so both agree on the port for every address.
func AgentPort(dev models.LANDevice) int {
	port := dev.Port
	if port == 0 {
		port = agentdial.DefaultPort
	}
	if dev.IsMTLS && dev.Port != 0 && port > agentdial.MTLSPortOffset {
		port -= agentdial.MTLSPortOffset // advertised port is mTLS; connectWithAutoTLS will add the offset back
	}
	return port
}

// AgentAddresses prefers the discovered IP when local name resolution is unreliable.
func AgentAddresses(dev models.LANDevice) []string {
	if dev.Mesh {
		return []string{dev.Hostname}
	}
	port := AgentPort(dev)

	ip, hostname := strings.TrimSpace(dev.IPAddress), strings.TrimSpace(dev.Hostname)
	hosts := []string{ip, hostname}
	// A zoned IPv6 literal (fe80::5741:1%enx0) can only come from the USB
	// well-known-address probe, which just proved the agent answers there. Such
	// a device is typically one whose mDNS is broken — that is why the probe
	// found it — so its .local name costs a full resolver timeout plus a dial
	// timeout before the address that works is even tried. It stays first.
	if strings.TrimSpace(dev.USB) != "" && !strings.Contains(ip, "%") {
		// A USB-NCM path exists. The routed Wi-Fi IP (dev.IPAddress) may be
		// black-holed by AP isolation on residential routers, so try the
		// link-local .local hostname (reachable over USB) first.
		hosts = []string{hostname, ip}
	}

	var addresses []string
	seen := make(map[string]bool)
	for _, host := range hosts {
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		addresses = append(addresses, agentdial.HostPort(host, port))
	}

	return addresses
}
