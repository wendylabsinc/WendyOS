package appconfig

import (
	"fmt"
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
	var first string
	for _, e := range entries {
		if e.Type != EntitlementNetwork {
			continue
		}
		value := EntitlementAnnotationValue(e)
		if e.Mode != "virtual" || first != "" && first != value {
			return fmt.Errorf("virtual requires one network policy per service; remove the conflicting network entitlement")
		}
		first = value
	}
	return nil
}

// Services that join one namespace inherit its routes, DNS and published
// ports. Compare effective settings, including defaults, before the join.
func CompatibleVirtualNetworks(a, b []Entitlement) bool {
	x, xok := VirtualNetwork(a)
	y, yok := VirtualNetwork(b)
	if !xok || !yok {
		return xok == yok
	}
	if x.AllowsInternet() != y.AllowsInternet() {
		return false
	}
	x.Internet, y.Internet = nil, nil
	return EntitlementAnnotationValue(x) == EntitlementAnnotationValue(y)
}
