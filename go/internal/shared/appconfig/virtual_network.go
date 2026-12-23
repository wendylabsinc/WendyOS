package appconfig

import (
	"fmt"
	"maps"
	"net/netip"
)

const DefaultVirtualServiceCIDR = "10.99.0.0/16"

// VirtualNetwork returns the effective virtual entitlement. Internet is opt-in;
// an omitted service CIDR uses the same range as the agent's DNS VIP table.
func VirtualNetwork(entries []Entitlement) (Entitlement, bool) {
	for _, e := range entries {
		if e.Type == EntitlementNetwork && e.Mode == "virtual" {
			if e.ServiceCIDR == "" {
				e.ServiceCIDR = DefaultVirtualServiceCIDR
			}
			return e, true
		}
	}
	return Entitlement{}, false
}

func (e Entitlement) AllowsInternet() bool {
	return e.Type == EntitlementNetwork && (e.Mode == "bridge" || (e.Mode == "virtual" && e.Internet != nil && *e.Internet))
}

// ValidateVirtualNetwork is also called on the merged config sent to the agent.
// A second network mode could change the OCI namespace or broaden its routes.
func ValidateVirtualNetwork(entries []Entitlement) error {
	for i, e := range entries {
		if e.Internet != nil && (e.Type != EntitlementNetwork || e.Mode != "virtual") {
			return fmt.Errorf("entry %d: internet requires network mode %q", i, "virtual")
		}
	}
	v, ok := VirtualNetwork(entries)
	if !ok {
		return nil
	}
	prefix, err := netip.ParsePrefix(v.ServiceCIDR)
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("virtual serviceCIDR %q must be an IPv4 subnet", v.ServiceCIDR)
	}
	// A public prefix (especially a default route) must never turn the
	// service route into an independent Internet grant.
	private := false
	for _, allowed := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		block := netip.MustParsePrefix(allowed)
		if block.Contains(prefix.Addr()) && block.Bits() <= prefix.Bits() {
			private = true
			break
		}
	}
	if !private {
		return fmt.Errorf("virtual serviceCIDR %q must be a private IPv4 subnet; use internet for public destinations", v.ServiceCIDR)
	}
	for _, e := range entries {
		if e.Type != EntitlementNetwork {
			continue
		}
		same, err := sameVirtualPolicy(v, e)
		if err != nil {
			return err
		}
		if e.Mode != "virtual" || !same {
			return fmt.Errorf("virtual requires one network policy per service; remove the conflicting network entitlement")
		}
	}
	return nil
}

type publishedEndpoint struct {
	host     uint16
	protocol string
	bind     netip.Addr
	scope    DiscoveryScope
}

func virtualPorts(e Entitlement) (map[publishedEndpoint]uint16, error) {
	ports := make(map[publishedEndpoint]uint16, len(e.Ports))
	peers := make(map[publishedEndpoint]bool, len(e.Ports))
	for _, p := range e.Ports {
		if p.Protocol == "" {
			p.Protocol = "tcp"
		}
		if p.Host == 0 || p.Container == 0 || (p.Protocol != "tcp" && p.Protocol != "udp") {
			return nil, fmt.Errorf("invalid virtual network port mapping")
		}
		bind, err := HostBindAddress(p.BindAddress)
		if err != nil {
			return nil, err
		}
		key := publishedEndpoint{p.Host, p.Protocol, bind, p.Scope()}
		if _, exists := ports[key]; exists {
			return nil, fmt.Errorf("virtual network port %d/%s is published more than once", p.Host, p.Protocol)
		}
		ports[key] = p.Container
		// The agent serves Wendy Net and Cloud from one listener per port.
		if p.Scope()&DiscoveryPeers != 0 {
			peer := publishedEndpoint{host: p.Host, protocol: p.Protocol}
			if peers[peer] {
				return nil, fmt.Errorf("virtual network port %d/%s reaches Wendy Net or Cloud from more than one entry; list both in one expose", p.Host, p.Protocol)
			}
			peers[peer] = true
		}
	}
	return ports, nil
}

// Services that join one namespace inherit its routes, DNS and published
// ports. Compare effective settings, including defaults, before the join.
func CompatibleVirtualNetworks(a, b []Entitlement) bool {
	x, xok := VirtualNetwork(a)
	y, yok := VirtualNetwork(b)
	if !xok || !yok {
		return xok == yok
	}
	same, err := sameVirtualPolicy(x, y)
	return err == nil && same
}

// Compare the routes and published endpoints themselves. Inherited entries
// can state a default explicitly or declare the same ports in another order.
func sameVirtualPolicy(x, y Entitlement) (bool, error) {
	route := func(e Entitlement) string {
		if e.ServiceCIDR == "" {
			return DefaultVirtualServiceCIDR
		}
		if p, err := netip.ParsePrefix(e.ServiceCIDR); err == nil {
			return p.Masked().String()
		}
		return e.ServiceCIDR
	}
	a, err := virtualPorts(x)
	if err != nil {
		return false, err
	}
	b, err := virtualPorts(y)
	return x.AllowsInternet() == y.AllowsInternet() && route(x) == route(y) && maps.Equal(a, b) && sameDiscoveryPolicy(x.ServiceDiscoveryPolicy, y.ServiceDiscoveryPolicy), err
}

func sameDiscoveryPolicy(a, b ServiceDiscoveryPolicy) bool {
	type rule struct {
		service             string
		container, external uint16
		scope               DiscoveryScope
		bind                netip.Addr
		generate            bool
	}
	publish := func(p ServiceDiscoveryPolicy) map[rule]bool {
		set := make(map[rule]bool, len(p.Publish))
		for _, r := range p.Publish {
			bind, _ := HostBindAddress(r.BindAddress)
			set[rule{r.Service, r.ContainerPort, r.ExternalPort, r.Scope(), bind, r.GenerateService}] = true
		}
		return set
	}
	browse := func(p ServiceDiscoveryPolicy) map[rule]bool {
		set := make(map[rule]bool, len(p.Browse))
		for _, r := range p.Browse {
			set[rule{service: r.Service, scope: r.Scope()}] = true
		}
		return set
	}
	return maps.Equal(publish(a), publish(b)) && maps.Equal(browse(a), browse(b))
}
