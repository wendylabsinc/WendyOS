package meshcatalog

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func lanTestInterface() localmesh.PhysicalLANInterface {
	_, subnet, _ := net.ParseCIDR("192.168.41.0/24")
	return localmesh.PhysicalLANInterface{Name: "eth7", Index: 7, IP: net.ParseIP("192.168.41.1"), Net: subnet}
}

func TestLANCacheKeepsDirectEndpointWithoutMeshRoute(t *testing.T) {
	now := time.Now()
	iface := lanTestInterface()
	source := net.ParseIP("192.168.41.22")
	cache := NewLANCache()
	msg := announcement("Camera", 60, 8080, "192.168.41.22")
	cache.Observe(iface, source, msg, now)
	services := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now.Add(time.Second))
	if len(services) != 1 || services[0].Port != 8080 || !services[0].Address.Equal(source) ||
		services[0].Records[1].(*dns.SRV).Target != "camera.local." {
		t.Fatalf("LAN endpoint changed: %+v", services)
	}
	// No Babel snapshot or signed catalog participates in this source.
	if got := cache.Snapshot(nil, now.Add(time.Second)); len(got) != 0 {
		t.Fatalf("disconnected interface projected %d LAN services", len(got))
	}
	goodbye := msg.Copy()
	for _, rr := range goodbye.Answer {
		rr.Header().Ttl = 0
	}
	cache.Observe(iface, source, goodbye, now.Add(2*time.Second))
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now.Add(2*time.Second)); len(got) != 0 {
		t.Fatalf("LAN goodbye retained %d services", len(got))
	}
	cache.Observe(iface, source, msg, now.Add(3*time.Second))
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now.Add(64*time.Second)); len(got) != 0 {
		t.Fatalf("LAN TTL expiry retained %d services", len(got))
	}
}

func TestLANCacheRejectsOffLinkAndForgedEndpoints(t *testing.T) {
	now := time.Now()
	iface := lanTestInterface()
	cache := NewLANCache()
	msg := announcement("Camera", 60, 8080, "192.168.41.22")
	cache.Observe(iface, net.ParseIP("192.168.42.22"), msg, now)
	cache.Observe(iface, net.ParseIP("192.168.41.23"), msg, now)
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now); len(got) != 0 {
		t.Fatalf("off-link or forged endpoint admitted: %+v", got)
	}
	cache.Observe(iface, net.ParseIP("192.168.41.22"), msg, now)
	wrong := iface
	wrong.Index++
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{wrong}, now); len(got) != 0 {
		t.Fatalf("wrong interface admitted: %+v", got)
	}
	wendy := announcement("wendy", 60, 43023, "192.168.41.22")
	for _, rr := range append(wendy.Answer, wendy.Extra...) {
		rr.Header().Name = replaceServiceType(rr.Header().Name, "_http._tcp", "_wendy-mesh._tcp")
		if ptr, ok := rr.(*dns.PTR); ok {
			ptr.Ptr = replaceServiceType(ptr.Ptr, "_http._tcp", "_wendy-mesh._tcp")
		}
	}
	cache.Observe(iface, net.ParseIP("192.168.41.22"), wendy, now)
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now); len(got) != 1 {
		t.Fatalf("carrier service leaked into app browse: %+v", got)
	}
}

func TestLANEndpointAllowsOrdinaryTenNetButRejectsMeshRanges(t *testing.T) {
	for _, check := range []struct {
		ip   string
		want bool
	}{
		{"10.42.1.7", true},
		{"10.88.1.7", false},
		{"10.99.1.7", false},
		{"127.0.0.1", false},
		{"224.0.0.251", false},
		{"fe80::1", true},
		{"fd00:41::22", true},
		{"fd45:b891:567f::1", false},
		{"::1", false},
		{"ff02::fb", false},
	} {
		if got := eligibleLANEndpoint(net.ParseIP(check.ip)); got != check.want {
			t.Errorf("eligibleLANEndpoint(%s)=%v, want %v", check.ip, got, check.want)
		}
	}
}

func TestLANBrowserRetainsServiceUntilLastPhysicalSourceEnds(t *testing.T) {
	now := time.Now()
	one := lanTestInterface()
	one.Cost = 64
	two := one
	two.Name, two.Index, two.IP, two.Cost = "wlan7", 8, net.ParseIP("192.168.41.2"), 128
	cache := NewLANCache()
	browser := &LANBrowser{cache: cache, current: []localmesh.PhysicalLANInterface{one, two}}
	source := net.ParseIP("192.168.41.22")
	msg := announcement("Camera", 60, 8080, "192.168.41.22")
	cache.Observe(one, source, msg, now)
	cache.Observe(two, source, msg, now)
	if got := browser.Snapshot(now); len(got) != 1 || got[0].Interface.Index != one.Index {
		t.Fatalf("duplicate interface projection = %+v", got)
	}
	goodbye := msg.Copy()
	for _, rr := range goodbye.Answer {
		rr.Header().Ttl = 0
	}
	cache.Observe(one, source, goodbye, now.Add(time.Second))
	if got := browser.Snapshot(now.Add(time.Second)); len(got) != 1 || got[0].Interface.Index != two.Index {
		t.Fatalf("last live LAN source lost: %+v", got)
	}
	cache.Observe(two, source, goodbye, now.Add(2*time.Second))
	if got := browser.Snapshot(now.Add(2 * time.Second)); len(got) != 0 {
		t.Fatalf("last source goodbye retained service: %+v", got)
	}
}

func replaceServiceType(value, old, new string) string {
	return strings.ReplaceAll(value, old, new)
}

func TestLANCacheExcludesRouterDiscoveryAcrossRecordPaths(t *testing.T) {
	for _, routerType := range []string{"_wendy-net._udp", "_WeNdY-NeT._UdP", "_wendy-net._tcp", "_WeNdY-NeT._TcP", "_wendy-mesh._tcp", "_WeNdY-MeSh._TcP"} {
		for _, enumerationOnly := range []bool{false, true} {
			t.Run(routerType+"/enumeration="+map[bool]string{false: "false", true: "true"}[enumerationOnly], func(t *testing.T) {
				now := time.Now()
				iface := lanTestInterface()
				source := net.ParseIP("192.168.41.22")
				cache := NewLANCache()
				router := announcement("Shared", 60, 43023, source.String())
				for _, rr := range append(router.Answer, router.Extra...) {
					rr.Header().Name = replaceServiceType(rr.Header().Name, "_http._tcp", routerType)
					if ptr, ok := rr.(*dns.PTR); ok {
						ptr.Ptr = replaceServiceType(ptr.Ptr, "_http._tcp", routerType)
					}
				}
				if enumerationOnly {
					router.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Name: "_services._dns-sd._udp.local.", Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 60}, Ptr: routerType + ".local."}}
				}
				cache.Observe(iface, source, router, now)
				if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now); len(got) != 0 {
					t.Fatalf("router RRset projected: %+v", got)
				}
				if got := cache.Types(iface, now); len(got) != 0 {
					t.Fatalf("router service queried: %v", got)
				}
				// The ordinary app shares the router's A record. Its UDP type
				// and endpoint must survive the router-service exclusion.
				app := announcement("Shared", 60, 8123, source.String())
				for _, rr := range append(app.Answer, app.Extra...) {
					rr.Header().Name = replaceServiceType(rr.Header().Name, "_http._tcp", "_echo._udp")
					if ptr, ok := rr.(*dns.PTR); ok {
						ptr.Ptr = replaceServiceType(ptr.Ptr, "_http._tcp", "_echo._udp")
					}
				}
				// Reuse the already cached router host address explicitly.
				app.Extra = app.Extra[:2]
				cache.Observe(iface, source, app, now)
				got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now)
				if len(got) != 1 || got[0].Protocol != "udp" || got[0].Port != 8123 || !got[0].Address.Equal(source) {
					t.Fatalf("ordinary app UDP sharing router host lost: %+v", got)
				}
				if types := cache.Types(iface, now); len(types) != 1 || types[0] != "_echo._udp" {
					t.Fatalf("ordinary app follow-up types: %v", types)
				}
			})
		}
	}
}

func lanIPv6TestInterface() localmesh.PhysicalLANInterface {
	iface := lanTestInterface()
	iface.IP, iface.Net, _ = net.ParseCIDR("fd00:41::1/64")
	return iface
}

func lanIPv6Announcement(instance string, address net.IP) *dns.Msg {
	msg := announcement(instance, 60, 8080, "192.168.41.22")
	for i, rr := range msg.Extra {
		if a, ok := rr.(*dns.A); ok {
			hdr := a.Hdr
			hdr.Rrtype = dns.TypeAAAA
			msg.Extra[i] = &dns.AAAA{Hdr: hdr, AAAA: address}
		}
	}
	return msg
}

func TestLANCacheValidatesIPv6AddressAndLink(t *testing.T) {
	now := time.Now()
	v6 := lanIPv6TestInterface()
	source := net.ParseIP("fd00:41::22")
	different := net.ParseIP("fd00:41::23")
	cache := NewLANCache()
	interfaces := []localmesh.PhysicalLANInterface{v6, lanTestInterface()}
	cache.Observe(v6, source, lanIPv6Announcement("Camera", different), now)
	cache.Observe(v6, net.ParseIP("fd00:42::22"), lanIPv6Announcement("Camera", net.ParseIP("fd00:42::22")), now)
	if got := cache.Snapshot(interfaces, now); len(got) != 0 {
		t.Fatalf("IPv6 observation admitted wrong address or link: %+v", got)
	}
	msg := lanIPv6Announcement("Camera", source)
	msg.Extra = append(msg.Extra, lanIPv6Announcement("Camera", different).Extra[2])
	cache.Observe(v6, source, msg, now)
	if got := cache.Snapshot(interfaces, now); len(got) != 1 || !got[0].Address.Equal(source) || !got[0].Interface.IP.Equal(v6.IP) {
		t.Fatalf("on-link AAAA was lost: %+v", got)
	}
	if got := cache.Snapshot(interfaces[1:], now); len(got) != 0 {
		t.Fatalf("IPv6 endpoint survived removal of local IPv6 address: %+v", got)
	}
}

func TestLANBrowserCoalescesDualStackResponder(t *testing.T) {
	now := time.Now()
	v4, v6 := lanTestInterface(), lanIPv6TestInterface()
	browser := NewLANBrowser(true, true)
	browser.current = []localmesh.PhysicalLANInterface{v4, v6}
	source4, source6 := net.ParseIP("192.168.41.22"), net.ParseIP("fd00:41::22")
	browser.cache.Observe(v6, source6, lanIPv6Announcement("Camera", source6), now.Add(time.Second))
	browser.cache.Observe(v4, source4, announcement("Camera", 60, 8080, source4.String()), now)
	if got := browser.Snapshot(now.Add(time.Second)); len(got) != 1 || !got[0].Address.Equal(source4) {
		t.Fatalf("dual-stack responder did not choose one IPv4 endpoint: %+v", got)
	}
	if got := browser.Snapshot(now.Add(59 * time.Second)); len(got) != 1 || !got[0].Address.Equal(source6) {
		t.Fatalf("live IPv6 alternative was lost: %+v", got)
	}
}

// A responder answers a query from another port than 5353 with lifetimes of
// at most ten seconds. Such an answer repeats what is known and must not
// shorten the lease its announcement gave.
func TestLANCacheKeepsLeaseWhenShortAnswerRepeatsRecords(t *testing.T) {
	now := time.Now()
	iface := lanTestInterface()
	source := net.ParseIP("192.168.41.22")
	cache := NewLANCache()
	cache.Observe(iface, source, announcement("Camera", 120, 8080, source.String()), now)
	cache.Observe(iface, source, announcement("Camera", 10, 8080, source.String()), now.Add(5*time.Second))
	got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now.Add(30*time.Second))
	if len(got) != 1 {
		t.Fatalf("short answer ended the announced lease: %+v", got)
	}
	if left := got[0].Expires.Sub(now); left != 120*time.Second {
		t.Fatalf("lease ends %s after the announcement, want 2m0s", left)
	}
	// Changed data is new: it carries its own lifetime.
	cache.Observe(iface, source, announcement("Camera", 10, 9090, source.String()), now.Add(31*time.Second))
	if got := cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now.Add(50*time.Second)); len(got) != 0 {
		t.Fatalf("changed record kept the old lease: %+v", got)
	}
}

// Announcements set the cache-flush bit on unique records and answers to
// other ports do not. Both describe the same service.
func TestLANBrowserCoalescesDualStackResponderAcrossCacheFlush(t *testing.T) {
	now := time.Now()
	v4, v6 := lanTestInterface(), lanIPv6TestInterface()
	browser := NewLANBrowser(true, true)
	browser.current = []localmesh.PhysicalLANInterface{v4, v6}
	source4, source6 := net.ParseIP("192.168.41.22"), net.ParseIP("fd00:41::22")
	flushed := announcement("Camera", 60, 8080, source4.String())
	for _, rr := range flushed.Extra {
		rr.Header().Class |= 1 << 15
	}
	browser.cache.Observe(v4, source4, flushed, now)
	browser.cache.Observe(v6, source6, lanIPv6Announcement("Camera", source6), now)
	if got := browser.Snapshot(now.Add(time.Second)); len(got) != 1 || !got[0].Address.Equal(source4) {
		t.Fatalf("cache-flush bit split one responder into %d services: %+v", len(got), got)
	}
}

// A computer on both the cable and the Wi-Fi answers on each link. When only
// its IPv6 address is usable on one of them, an app would get a second target
// that a service listening on IPv4 alone never answers.
func TestLANBrowserCoalescesResponderSeenOnTwoLinks(t *testing.T) {
	now := time.Now()
	wifi, cable := lanTestInterface(), lanIPv6TestInterface()
	wifi.Name, wifi.Index, wifi.Cost = "wlan7", 8, 128
	cable.Cost = 64
	browser := NewLANBrowser(true, true)
	browser.current = []localmesh.PhysicalLANInterface{wifi, cable}
	source4, source6 := net.ParseIP("192.168.41.22"), net.ParseIP("fd00:41::22")
	browser.cache.Observe(cable, source6, lanIPv6Announcement("Camera", source6), now)
	browser.cache.Observe(wifi, source4, announcement("Camera", 60, 8080, source4.String()), now)
	got := browser.Snapshot(now.Add(time.Second))
	if len(got) != 1 || !got[0].Address.Equal(source4) || got[0].Interface.Index != wifi.Index {
		t.Fatalf("responder on two links did not become one IPv4 endpoint: %+v", got)
	}
	// Another computer with the same instance name keeps its own endpoint.
	other := announcement("Camera", 60, 8080, "192.168.41.23")
	other.Extra[0].(*dns.SRV).Target = "camera-2.local."
	other.Extra[2].Header().Name = "camera-2.local."
	browser.cache.Observe(wifi, net.ParseIP("192.168.41.23"), other, now)
	if got := browser.Snapshot(now.Add(time.Second)); len(got) != 2 {
		t.Fatalf("a second host lost its endpoint: %+v", got)
	}
}
