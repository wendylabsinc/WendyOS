package meshcatalog

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func catalogPublicationScope(scope AppScope, catalog *Catalog) AppScope {
	scope.Publish = func(spec PublishSpec, _ uint16, now time.Time) (Record, error) {
		return catalog.Publish(spec, now)
	}
	appID := scope.AppID
	scope.Withdraw = func(serviceID string, now time.Time) (Record, error) {
		return catalog.Remove(appID, serviceID, now)
	}
	return scope
}

func newCatalogCollector(scope AppScope, catalog *Catalog) (*Collector, error) {
	return NewCollector(catalogPublicationScope(scope, catalog))
}

func announcement(instance string, ttl uint32, port uint16, address string) *dns.Msg {
	typeName := "_http._tcp.local."
	full := instance + "." + typeName
	target := strings.ToLower(instance) + ".local."
	header := func(name string, typ uint16) dns.RR_Header {
		return dns.RR_Header{Name: name, Rrtype: typ, Class: dns.ClassINET, Ttl: ttl}
	}
	return &dns.Msg{MsgHdr: dns.MsgHdr{Response: true},
		Answer: []dns.RR{&dns.PTR{Hdr: header(typeName, dns.TypePTR), Ptr: full}},
		Extra: []dns.RR{
			&dns.SRV{Hdr: header(full, dns.TypeSRV), Port: port, Target: target},
			&dns.TXT{Hdr: header(full, dns.TypeTXT), Txt: []string{"path=/"}},
			&dns.A{Hdr: header(target, dns.TypeA), A: net.ParseIP(address)},
		}}
}

func TestCollectorBindsAppSourcePortAndGoodbye(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p535, "default", nil, nil)
	collector, err := newCatalogCollector(AppScope{AppID: "com.wendy.test", AppIP: net.ParseIP("10.79.99.162"),
		BridgeIndex: 7, AllowedTypes: []string{"_http._tcp"}, Ports: map[uint16]uint16{8080: 18080}}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	msg := announcement("Camera", 60, 8080, "10.79.99.162")
	if changed, err := collector.Observe(msg, net.ParseIP("10.79.99.163"), 7, f.now); err != nil || len(changed) != 0 {
		t.Fatalf("other app IP admitted: %d %v", len(changed), err)
	}
	if changed, err := collector.Observe(msg, net.ParseIP("10.79.99.162"), 8, f.now); err != nil || len(changed) != 0 {
		t.Fatalf("other bridge admitted: %d %v", len(changed), err)
	}
	if changed, err := collector.Observe(announcement("WrongPort", 60, 8081, "10.79.99.162"), net.ParseIP("10.79.99.162"), 7, f.now); err != nil || len(changed) != 0 {
		t.Fatalf("undeclared port admitted: %d %v", len(changed), err)
	}
	if changed, err := collector.Observe(announcement("WrongIP", 60, 8080, "10.79.99.163"), net.ParseIP("10.79.99.162"), 7, f.now); err != nil || len(changed) != 0 {
		t.Fatalf("forged address admitted: %d %v", len(changed), err)
	}
	changed, err := collector.Observe(msg, net.ParseIP("10.79.99.162"), 7, f.now)
	if err != nil || len(changed) != 1 {
		t.Fatalf("valid app publication = %d %v", len(changed), err)
	}
	records := catalog.Snapshot(f.now)
	if len(records) != 1 || records[0].HostPort != 18080 || records[0].Instance != "Camera" {
		t.Fatalf("signed publication = %+v", records)
	}
	if changed, err := collector.Observe(msg, net.ParseIP("10.79.99.162"), 7, f.now.Add(time.Second)); err != nil || len(changed) != 0 {
		t.Fatalf("duplicate advertisement caused generation churn: %d %v", len(changed), err)
	}
	second := announcement("Other", 60, 8080, "10.79.99.162")
	if changed, err := collector.Observe(second, net.ParseIP("10.79.99.162"), 7, f.now.Add(time.Second)); err != nil || len(changed) != 1 {
		t.Fatalf("second same-type service = %d %v", len(changed), err)
	}
	if got := catalog.Snapshot(f.now.Add(time.Second)); len(got) != 2 {
		t.Fatalf("PTRs collapsed: %v", got)
	}
	goodbye := &dns.Msg{MsgHdr: dns.MsgHdr{Response: true}, Answer: []dns.RR{
		&dns.PTR{Hdr: dns.RR_Header{Name: "_http._tcp.local.", Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 0}, Ptr: "Camera._http._tcp.local."},
	}}
	if changed, err := collector.Observe(goodbye, net.ParseIP("10.79.99.162"), 7, f.now.Add(2*time.Second)); err != nil || len(changed) != 1 {
		t.Fatalf("goodbye = %d %v", len(changed), err)
	}
	if got := catalog.Snapshot(f.now.Add(2 * time.Second)); len(got) != 1 || got[0].Instance != "Other" {
		t.Fatalf("goodbye removed wrong service: %+v", got)
	}
	if changed, err := collector.Sweep(f.now.Add(61 * time.Second)); err != nil || len(changed) != 1 {
		t.Fatalf("TTL expiry should sign one removal: %d %v", len(changed), err)
	}
	if len(catalog.Snapshot(f.now.Add(61*time.Second))) != 0 {
		t.Fatal("expired service still visible")
	}
}

func TestCollectorAnyValidTCPTypeAndLifecycleWithdrawal(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p535, "default", nil, nil)
	collector, err := newCatalogCollector(AppScope{AppID: "com.wendy.test", AppIP: net.ParseIP("10.79.99.162"),
		BridgeIndex: 7, Ports: map[uint16]uint16{8080: 18080}}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := collector.Observe(announcement("Camera", 60, 8080, "10.79.99.162"),
		net.ParseIP("10.79.99.162"), 7, f.now)
	if err != nil || len(changed) != 1 {
		t.Fatalf("unlisted valid type: %d %v", len(changed), err)
	}
	changed, err = collector.WithdrawAll(f.now.Add(time.Second))
	if err != nil || len(changed) != 1 {
		t.Fatalf("lifecycle withdrawal: %d %v", len(changed), err)
	}
	if len(catalog.Snapshot(f.now.Add(time.Second))) != 0 {
		t.Fatal("stopped app remains advertised")
	}
	if len(collector.published) != 0 || len(collector.records) != 0 {
		t.Fatal("collector retains stopped app state")
	}
}

func TestCollectorPublishesUDPOnlyThroughUDPEntitlement(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p535, "default", nil, nil)
	udpAnnouncement := func() *dns.Msg {
		msg := announcement("Echo", 60, 7777, "10.79.99.162")
		for _, rr := range append(msg.Answer, msg.Extra...) {
			rr.Header().Name = strings.ReplaceAll(rr.Header().Name, "_http._tcp", "_wendy-echo._udp")
			if ptr, ok := rr.(*dns.PTR); ok {
				ptr.Ptr = strings.ReplaceAll(ptr.Ptr, "_http._tcp", "_wendy-echo._udp")
			}
		}
		return msg
	}
	appIP := net.ParseIP("10.79.99.162")
	tcpOnly, err := newCatalogCollector(AppScope{AppID: "com.wendy.test", AppIP: appIP,
		BridgeIndex: 7, Ports: map[uint16]uint16{7777: 18080}}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := tcpOnly.Observe(udpAnnouncement(), appIP, 7, f.now); err != nil || len(changed) != 0 {
		t.Fatalf("TCP mapping authorized UDP DNS-SD: %d %v", len(changed), err)
	}
	udpAllowed, err := newCatalogCollector(AppScope{AppID: "com.wendy.test", AppIP: appIP,
		BridgeIndex: 7, UDPPorts: map[uint16]uint16{7777: 47777}}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := udpAllowed.Observe(udpAnnouncement(), appIP, 7, f.now); err != nil || len(changed) != 1 {
		t.Fatalf("UDP DNS-SD publication = %d %v", len(changed), err)
	}
	records := catalog.Snapshot(f.now)
	if len(records) != 1 || records[0].HostPort != 47777 || records[0].Type != "_wendy-echo._udp" {
		t.Fatalf("wrong authorized UDP projection: %+v", records)
	}
}

func TestCollectorAcceptsAnEmptyDNSSDTextRecord(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p535, "default", nil, nil)
	ip := net.ParseIP("10.79.99.162")
	collector, err := newCatalogCollector(AppScope{AppID: "com.wendy.test", AppIP: ip,
		BridgeIndex: 7, Ports: map[uint16]uint16{8080: 18080}}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	msg := announcement("EmptyTXT", 60, 8080, ip.String())
	msg.Extra[1].(*dns.TXT).Txt = []string{""}
	records, err := collector.Observe(msg, ip, 7, f.now)
	if err != nil || len(records) != 1 || len(records[0].TXT) != 0 {
		t.Fatalf("empty TXT advertisement: %+v, %v", records, err)
	}
	projected, err := projectWendyNetDNS(records, "com.wendy.browser", func(string, Record) bool { return true }, testVIPs(t), f.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, rr := range projected {
		if txt, ok := rr.(*dns.TXT); ok && len(txt.Txt) == 1 && txt.Txt[0] == "wendy-source=wendy-net" {
			return
		}
	}
	t.Fatal("projected service with empty TXT is missing the Wendy Net source")
}
