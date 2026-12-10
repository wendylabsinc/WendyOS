package meshcatalog

import (
	"net"
	"slices"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestLANPublicationsAdvertiseOnlyListenerAddresses(t *testing.T) {
	v4, v6 := lanTestInterface(), lanIPv6TestInterface()
	linkLocal := v6
	linkLocal.IP, linkLocal.Net, _ = net.ParseCIDR("fe80::1/64")
	now := time.Now()
	for _, tt := range []struct {
		name, bind string
		worker     localmesh.PhysicalLANInterface
		addresses  []localmesh.PhysicalLANInterface
		want       []string
	}{
		{"default dual-stack", "", v4, []localmesh.PhysicalLANInterface{v4, v6}, []string{v4.IP.String(), v6.IP.String()}},
		{"explicit dual-stack over IPv6", "0:0:0:0:0:0:0:0", v6, []localmesh.PhysicalLANInterface{v4, v6}, []string{v4.IP.String(), v6.IP.String()}},
		{"IPv4-only link", "::", v4, []localmesh.PhysicalLANInterface{v4}, []string{v4.IP.String()}},
		{"IPv6-only link", "::", v6, []localmesh.PhysicalLANInterface{v6}, []string{v6.IP.String()}},
		{"IPv4 wildcard", "0.0.0.0", v4, []localmesh.PhysicalLANInterface{v4, v6}, []string{v4.IP.String()}},
		{"IPv4 wildcard on IPv6 transport", "0.0.0.0", v6, []localmesh.PhysicalLANInterface{v4, v6}, nil},
		{"specific IPv4", v4.IP.String(), v4, []localmesh.PhysicalLANInterface{v4, v6}, []string{v4.IP.String()}},
		{"specific IPv6", v6.IP.String(), v6, []localmesh.PhysicalLANInterface{v4, v6}, []string{v6.IP.String()}},
		{"address on a different adapter", "fd00:42::1", v6, []localmesh.PhysicalLANInterface{v4, v6}, nil},
		{"IPv6 link-local zone", "fe80::1%eth7", linkLocal, []localmesh.PhysicalLANInterface{linkLocal}, []string{"fe80::1"}},
		{"IPv6 link-local numeric zone", "fe80::1%7", linkLocal, []localmesh.PhysicalLANInterface{linkLocal}, []string{"fe80::1"}},
		{"IPv6 link-local wrong zone", "fe80::1%eth8", linkLocal, []localmesh.PhysicalLANInterface{linkLocal}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			browser := NewLANBrowser(true, true)
			browser.Publish("service", LANPublication{Bind: tt.bind, Expires: now.Add(time.Minute),
				Service: PublishSpec{Type: "_http._tcp", Instance: "Camera", HostPort: 8080}})
			records := browser.publicationRecords(tt.worker, now, tt.addresses...)
			if len(tt.want) == 0 {
				if len(records) != 0 {
					t.Fatalf("published on a nonmatching link: %v", records)
				}
				return
			}
			target := records[1].(*dns.SRV).Target
			checkAddresses := func(records []dns.RR) {
				var got []string
				for _, rr := range records {
					var ip net.IP
					switch r := rr.(type) {
					case *dns.A:
						ip = r.A
					case *dns.AAAA:
						ip = r.AAAA
					default:
						continue
					}
					if rr.Header().Name != target {
						t.Fatalf("address not attached to SRV target %q: %v", target, rr)
					}
					got = append(got, ip.String())
				}
				if !slices.Equal(got, tt.want) {
					t.Fatalf("addresses = %v, want %v", got, tt.want)
				}
			}
			checkAddresses(records)
			for _, rr := range records[:2] {
				query := new(dns.Msg)
				query.SetQuestion(rr.Header().Name, rr.Header().Rrtype)
				answer := AnswerMDNS(query, records)
				if answer == nil {
					t.Fatal("no DNS-SD answer")
				}
				checkAddresses(answer.Extra)
			}
		})
	}
}
