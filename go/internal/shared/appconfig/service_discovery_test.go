package appconfig

import "testing"

func TestNetworkDiscoveryRoundTrip(t *testing.T) {
	cfg, err := LoadFromBytes([]byte(`{
		"appId":"com.example.discovery",
		"entitlements":[{"type":"network","mode":"virtual","internet":false,
			"ports":[{"containerPort":8080,"externalPort":18080,"expose":["host"],"bindAddress":"192.168.1.20"},{"container":53,"host":5353,"protocol":"udp"}],
			"browse":[{"service":"*","sources":["host"]}],
			"publish":[{"service":"_http._tcp","containerPort":8080,"externalPort":9000,"generateService":true},{"service":"_http._tcp","expose":["host"]}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	e := cfg.Entitlements[0]
	got := ParseEntitlementAnnotation(e.Type, EntitlementAnnotationValue(e))
	if len(got.Ports) != 2 || got.Ports[0].Host != 18080 || got.Ports[0].Scope() != DiscoveryHost ||
		got.Ports[1].Container != 53 || got.Ports[1].Scope() != DiscoveryPeers {
		t.Fatalf("port mapping lost in annotation: %+v", got.Ports)
	}
	if !got.Publish[0].GenerateService || got.Publish[1].GenerateService {
		t.Fatal("generated publication changed during annotation round trip")
	}
	if !got.BrowseAllowed("_ipp._tcp", DiscoveryHost) || got.BrowseAllowed("_ipp._tcp", DiscoveryCloud) {
		t.Fatal("browse scope changed")
	}
	if port, _, ok := got.Publication("_http._tcp", 8080, DiscoveryCloud); !ok || port != 9000 {
		t.Fatalf("Cloud publication = %d, %v", port, ok)
	}
	if port, _, ok := got.Publication("_http._tcp", 8080, DiscoveryHost); !ok || port != 8080 {
		t.Fatalf("host publication = %d, %v", port, ok)
	}
}

func TestNetworkDiscoveryRejectsInvalidRules(t *testing.T) {
	for _, fields := range []string{
		`"browse":[{"service":"*","sources":["wendyNet"]}]`,
		`"browse":[{"service":"*","source":["host"]}]`,
		`"browse":[{"service":"*","sources":[]}]`,
		`"browse":[{"service":"*","sources":null}]`,
		`"browse":[{"service":"*","containerPort":8080}]`,
		`"publish":[{"service":"_http._tcp","bindAddress":"192.168.1.20"}]`,
		`"publish":[{"service":"_http._tcp","generateService":true}]`,
		`"publish":[{"service":"*","generateService":true,"containerPort":8080}]`,
		`"publish":[{"service":"_http._tcp","generateService":null}]`,
		`"publish":[{"service":"http"}]`,
		`"publish":[{"service":"_http._tcp","containerPort":0}]`,
		`"publish":[{"service":"_http._tcp","externalPort":0}]`,
		`"publish":[{"service":"_http._tcp","expose":null}]`,
		`"ports":[{"containerPort":80,"container":81}]`,
		`"ports":[{"containerPort":80,"expose":null}]`,
		`"ports":[{"containerPort":80,"bindAddress":"127.0.0.1","expose":["cloud"]}]`,
	} {
		t.Run(fields, func(t *testing.T) {
			cfg, err := LoadFromBytes([]byte(`{"appId":"com.example.discovery","entitlements":[{"type":"network","mode":"virtual",` + fields + `}]}`))
			if err == nil {
				err = cfg.Validate()
			}
			if err == nil {
				t.Fatal("accepted an invalid network rule")
			}
		})
	}
}

func TestNetworkDiscoveryScopeMatrix(t *testing.T) {
	for name, mask := range map[string]DiscoveryScope{"wendy-net": DiscoveryWendyNet, "cloud": DiscoveryCloud, "host": DiscoveryHost} {
		t.Run(name, func(t *testing.T) {
			for _, publish := range []string{"*", "_echo._tcp", "_echo._udp"} {
				policy := ServiceDiscoveryPolicy{
					Publish: []PublishRule{{Service: publish, Expose: []string{name}}},
					Browse:  []BrowseRule{{Service: publish, Sources: []string{name}}},
				}
				for _, transport := range []DiscoveryScope{DiscoveryWendyNet, DiscoveryCloud, DiscoveryHost} {
					for _, typ := range []string{"_echo._tcp", "_echo._udp"} {
						want := transport == mask && (publish == "*" || publish == typ)
						port, _, ok := policy.Publication(typ, 9090, transport)
						if ok != want || policy.BrowseAllowed(typ, transport) != want || want && port != 9090 {
							t.Fatalf("service=%s rule=%s scope=%v port=%d published=%v, want %v", typ, publish, transport, port, ok, want)
						}
					}
				}
			}
		})
	}
}

func TestHostBindAddress(t *testing.T) {
	for input, want := range map[string]string{
		"":                   "::",
		"0:0:0:0:0:0:0:0":    "::",
		"0.0.0.0":            "0.0.0.0",
		"192.168.1.4":        "192.168.1.4",
		"::ffff:192.168.1.4": "192.168.1.4",
		"fd00:0:0:0::1":      "fd00::1",
		"fe80:0:0:0::1%eth0": "fe80::1%eth0",
		"fe80::1%2":          "fe80::1%2",
	} {
		got, err := HostBindAddress(input)
		if err != nil || got.String() != want {
			t.Errorf("HostBindAddress(%q) = %v, %v; want %s", input, got, err, want)
		}
	}
	for _, input := range []string{"[::]", "localhost", "224.0.0.251", "ff02::fb", "fe80::1", "fd00::1%eth0", "192.0.2.1%eth0", "::ffff:169.254.1.1%eth0"} {
		if got, err := HostBindAddress(input); err == nil {
			t.Errorf("invalid bind %q accepted as %v", input, got)
		}
	}
}
