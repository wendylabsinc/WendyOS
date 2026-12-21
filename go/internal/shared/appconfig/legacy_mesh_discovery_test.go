package appconfig

import "testing"

// Apps deployed with the deprecated mesh mode before publish and browse
// existed must keep discovering and advertising after an agent update.
func TestLegacyMeshWithoutRulesKeepsImplicitDiscovery(t *testing.T) {
	network := Entitlement{Type: EntitlementNetwork, Mode: "mesh", Ports: []PortMapping{
		{Host: 18080, Container: 8080},
		{Host: 19000, Container: 9000, Protocol: "udp"},
	}}
	policy := network.DiscoveryPolicy()

	if port, _, ok := policy.Publication("_http._tcp", 8080, DiscoveryWendyNet); !ok || port != 18080 {
		t.Fatalf("TCP announcement on a mapped port: got (%d, %v), want (18080, true)", port, ok)
	}
	if port, _, ok := policy.Publication("_telemetry._udp", 9000, DiscoveryWendyNet); !ok || port != 19000 {
		t.Fatalf("UDP announcement on a mapped port: got (%d, %v), want (19000, true)", port, ok)
	}
	for _, denied := range []struct {
		service string
		port    uint16
		scope   DiscoveryScope
	}{
		{"_http._tcp", 8081, DiscoveryWendyNet},      // unmapped port
		{"_telemetry._udp", 8080, DiscoveryWendyNet}, // TCP mapping, UDP type
		{"_http._tcp", 9000, DiscoveryWendyNet},      // UDP mapping, TCP type
		{"_http._tcp", 8080, DiscoveryCloud},         // legacy mesh never used Cloud
		{"_http._tcp", 8080, DiscoveryHost},
	} {
		if _, _, ok := policy.Publication(denied.service, denied.port, denied.scope); ok {
			t.Errorf("Publication(%s, %d, %v) allowed; legacy mesh did not publish it", denied.service, denied.port, denied.scope)
		}
	}
	if !policy.BrowseAllowed("_http._tcp", DiscoveryWendyNet) || !policy.BrowseAllowed("_ipp._tcp", DiscoveryHost) {
		t.Fatal("legacy mesh must browse Wendy Net and the host LAN")
	}
	if policy.BrowseAllowed("_http._tcp", DiscoveryCloud) {
		t.Fatal("legacy mesh must not browse Cloud")
	}
}

func TestDiscoveryPolicyIsExplicitOutsideLegacyMesh(t *testing.T) {
	ports := []PortMapping{{Host: 18080, Container: 8080}}
	virtual := Entitlement{Type: EntitlementNetwork, Mode: "virtual", Ports: ports}
	if p := virtual.DiscoveryPolicy(); len(p.Publish) != 0 || len(p.Browse) != 0 {
		t.Fatalf("virtual network without rules got implicit discovery: %+v", p)
	}
	// A mesh manifest that already uses host exposure was written for rules.
	exposed := Entitlement{Type: EntitlementNetwork, Mode: "mesh", Ports: []PortMapping{{Host: 18080, Container: 8080, Expose: []string{"host"}}}}
	if p := exposed.DiscoveryPolicy(); len(p.Publish) != 0 || len(p.Browse) != 0 {
		t.Fatalf("mesh network with expose got implicit discovery: %+v", p)
	}
	explicit := Entitlement{Type: EntitlementNetwork, Mode: "mesh", Ports: ports}
	explicit.Browse = []BrowseRule{{Service: "_ipp._tcp", Sources: []string{"wendy-net"}}}
	p := explicit.DiscoveryPolicy()
	if len(p.Publish) != 0 || len(p.Browse) != 1 || p.BrowseAllowed("_http._tcp", DiscoveryWendyNet) {
		t.Fatalf("legacy mesh with explicit rules must use only those rules: %+v", p)
	}
}
