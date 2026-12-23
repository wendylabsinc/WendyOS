package appconfig

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"strings"
)

func TestVirtualNetworkManifestAndAnnotation(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(SchemaJSON), &doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("entitlement.json", defOf(t, doc, "entitlement")); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("entitlement.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		input           string
		valid, internet bool
	}{
		{`{"type":"network","mode":"virtual"}`, true, false},
		{`{"type":"network","mode":"virtual","internet":false}`, true, false},
		{`{"type":"network","mode":"virtual","internet":true,"serviceCIDR":"10.42.0.0/16","ports":[{"host":5555,"container":2222,"protocol":"udp"}]}`, true, true},
		{`{"type":"network","mode":"bridge"}`, true, true},
		{`{"type":"network","mode":"mesh","serviceCIDR":"10.99.0.0/16"}`, true, false},
		{`{"type":"network","internet":true}`, false, false},
		{`{"type":"network","mode":"bridge","internet":false}`, false, false},
		{`{"type":"network","mode":"mesh","internet":true,"serviceCIDR":"10.42.0.0/16"}`, false, false},
		{`{"type":"network","mode":"virtual","internet":"false"}`, false, false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var raw any
			if err := json.Unmarshal([]byte(tc.input), &raw); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(raw); (err == nil) != tc.valid {
				t.Fatalf("schema result: %v", err)
			}
			var e Entitlement
			err := json.Unmarshal([]byte(tc.input), &e)
			if err == nil {
				err = validateEntitlements([]Entitlement{e}, "entitlements")
			}
			if (err == nil) != tc.valid {
				t.Fatalf("manifest result: %v", err)
			}
			if !tc.valid {
				return
			}
			got := ParseEntitlementAnnotation(e.Type, EntitlementAnnotationValue(e))
			if !reflect.DeepEqual(e, got) || got.AllowsInternet() != tc.internet {
				t.Fatalf("round trip: %+v -> %+v", e, got)
			}
		})
	}
}

func TestVirtualNetworkEffectivePolicy(t *testing.T) {
	v := Entitlement{Type: EntitlementNetwork, Mode: "virtual"}
	explicit := v
	no, yes := false, true
	explicit.Internet = &no
	explicit.ServiceCIDR = DefaultVirtualServiceCIDR
	if !CompatibleVirtualNetworks([]Entitlement{v}, []Entitlement{explicit}) {
		t.Fatal("default policies should match")
	}
	explicit.Internet = &yes
	if CompatibleVirtualNetworks([]Entitlement{v}, []Entitlement{explicit}) {
		t.Fatal("shared group accepted conflicting internet grants")
	}
	if ValidateVirtualNetwork([]Entitlement{v, explicit}) == nil {
		t.Fatal("service accepted conflicting grants")
	}
	if ValidateVirtualNetwork([]Entitlement{v, {Type: EntitlementNetwork, Mode: "host"}}) == nil {
		t.Fatal("service accepted conflicting namespace modes")
	}
	for _, cidr := range []string{"0.0.0.0/0", "10.0.0.0/7", "8.8.8.0/24", "::/0"} {
		v.ServiceCIDR = cidr
		if ValidateVirtualNetwork([]Entitlement{v}) == nil {
			t.Errorf("accepted public service route %q", cidr)
		}
	}
}

func TestVirtualNetworkEquivalentDeclarations(t *testing.T) {
	one := Entitlement{Type: EntitlementNetwork, Mode: "virtual", Ports: []PortMapping{{Host: 80, Container: 81}, {Host: 82, Container: 83, Protocol: "udp"}}}
	no := false
	two := one
	two.Ports = []PortMapping{one.Ports[1], {Host: 80, Container: 81, Protocol: "tcp"}}
	two.Internet = &no
	two.ServiceCIDR = DefaultVirtualServiceCIDR
	if err := ValidateVirtualNetwork([]Entitlement{one, two}); err != nil {
		t.Fatal(err)
	}
	duplicated := two
	duplicated.Ports = append(append([]PortMapping{}, two.Ports...), PortMapping{Host: 80, Container: 81})
	if err := ValidateVirtualNetwork([]Entitlement{one, duplicated}); err == nil {
		t.Fatal("accepted a repeated inherited port")
	}
	two.Ports = append(two.Ports, PortMapping{Host: 80, Container: 90})
	if err := ValidateVirtualNetwork([]Entitlement{two}); err == nil {
		t.Fatal("accepted conflicting TCP targets")
	}
}

// The agent serves one Wendy Net and Cloud listener per port. Two entries
// that both reach peers through one port fail there, after the build.
func TestVirtualNetworkRejectsPortSplitAcrossPeerScopes(t *testing.T) {
	entry := func(ports ...PortMapping) []Entitlement {
		return []Entitlement{{Type: EntitlementNetwork, Mode: "virtual", ServiceCIDR: DefaultVirtualServiceCIDR, Ports: ports}}
	}
	split := entry(PortMapping{Host: 80, Container: 8080, Expose: []string{"wendy-net"}},
		PortMapping{Host: 80, Container: 8080, Expose: []string{"cloud"}})
	if err := ValidateVirtualNetwork(split); err == nil || !strings.Contains(err.Error(), "80/tcp") {
		t.Fatalf("port split across wendy-net and cloud: %v", err)
	}
	implicit := entry(PortMapping{Host: 80, Container: 8080}, PortMapping{Host: 80, Container: 8080, Expose: []string{"cloud", "host"}})
	if err := ValidateVirtualNetwork(implicit); err == nil {
		t.Fatal("accepted a port that reaches peers twice, once by default")
	}
	// One entry for peers and others for host addresses is what the agent serves.
	together := entry(PortMapping{Host: 80, Container: 8080, Expose: []string{"wendy-net", "cloud"}},
		PortMapping{Host: 80, Container: 8080, Expose: []string{"host"}, BindAddress: "127.0.0.1"},
		PortMapping{Host: 80, Container: 8080, Expose: []string{"host"}, BindAddress: "192.168.1.10"},
		PortMapping{Host: 80, Container: 8080, Protocol: "udp"})
	if err := ValidateVirtualNetwork(together); err != nil {
		t.Fatal(err)
	}
}
