package vpn

import (
	"testing"

	"github.com/miekg/dns"
)

func TestPrivateDNSRoutes(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const thor = "22222222-2222-4222-8222-222222222222"
	const other = "33333333-3333-4333-8333-333333333333"
	const shortName = "AGX-THOR-02.WENDY.INTERNAL."
	routes, err := BuildRoutes([]Route{
		{Selector: "cloud://api.example.org:443/tenant/" + tenant + "/asset/" + thor, Name: "agx-thor-02"},
		{Selector: "mesh://" + tenant + "/" + thor, Name: "agx-thor-02"},
		{Selector: "mesh://" + tenant + "/" + other, Name: "agx-thor-02"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		routes  []Route
		address string
	}{
		{shortName, routes[:1], routes[0].Address},
		{shortName, routes[:2], routes[1].Address},
		{shortName, routes, ""},
		{"device-" + thor + ".wendy.internal.", routes, routes[1].Address},
		{"device-" + thor + ".mesh.wendy.internal.", routes[:1], routes[0].Address},
		{"absent.wendy.internal.", routes, ""},
	} {
		query := new(dns.Msg).SetQuestion(tt.name, dns.TypeA)
		wire, err := query.Pack()
		if err != nil {
			t.Fatal(err)
		}
		wire, err = AnswerDNS(wire, tt.routes)
		if err != nil {
			t.Fatal(err)
		}
		var reply dns.Msg
		if err := reply.Unpack(wire); err != nil {
			t.Fatal(err)
		}
		if tt.address == "" {
			if reply.Rcode != dns.RcodeNameError || len(reply.Answer) != 0 {
				t.Fatalf("%s with %d routes resolved an unknown or ambiguous device: %+v", tt.name, len(tt.routes), reply)
			}
			continue
		}
		if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 1 {
			t.Fatalf("%s with %d routes did not resolve: %+v", tt.name, len(tt.routes), reply)
		}
		if address, ok := reply.Answer[0].(*dns.A); !ok || address.A.String() != tt.address {
			t.Fatalf("%s with %d routes returned %s instead of %s", tt.name, len(tt.routes), reply.Answer[0], tt.address)
		}
	}
}
