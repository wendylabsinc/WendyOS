package meshcatalog

import (
	"net"
	"slices"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestHostBrowserQueriesEntitledTypesWithoutEnumeration(t *testing.T) {
	browser := NewLANBrowser(true, true)
	iface := lanTestInterface()
	now := time.Now()
	source := net.ParseIP("192.168.41.22")
	browser.cache.Observe(iface, source, announcement("Camera", 60, 8080, source.String()), now)
	if types := browser.queryTypes(iface, now); len(types) != 0 {
		t.Fatalf("no app requested a query: %v", types)
	}
	browser.Browse("exact", []string{"_ipp._tcp"})
	if types := browser.queryTypes(iface, now); !slices.Equal(types, []string{"_ipp._tcp"}) {
		t.Fatalf("explicit service should be queried before being observed: %v", types)
	}
	browser.Browse("all", []string{"*"})
	want := []string{"_http._tcp", "_ipp._tcp", "_services._dns-sd._udp"}
	if types := browser.queryTypes(iface, now); !slices.Equal(types, want) {
		t.Fatalf("combined subscriptions queried %v, want %v", types, want)
	}
	browser.Browse("exact", nil)
	browser.Browse("all", nil)
	if types := browser.queryTypes(iface, now); len(types) != 0 {
		t.Fatalf("stopped apps retained browse types: %v", types)
	}
}

func TestLANProjectionSurvivesBabelRouteLossAndWithdrawsOnGoodbye(t *testing.T) {
	f := newFixture(t)
	local, identities := f.newCatalog(t, p533, "default", nil, nil)
	remote, _ := f.newCatalog(t, p535, "default", nil, nil)
	if _, err := identities.Put(f.creds[p535].Certificate.Certificate, f.now); err != nil {
		t.Fatal(err)
	}
	w, err := remote.Publish(testSpec(), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.acceptTestRecord(w, f.now); err != nil {
		t.Fatal(err)
	}
	var view localmesh.NodeSnapshot
	bridge, err := newCatalogBridge(AppScope{AppID: "com.wendy.browse", AppIP: net.ParseIP("10.42.2.2"), BridgeIndex: 8},
		local, testVIPs(t), func(string, Record) bool { return true }, func(Record) {}, func() localmesh.NodeSnapshot { return view })
	if err != nil {
		t.Fatal(err)
	}
	iface := lanTestInterface()
	cache := NewLANCache()
	source := net.ParseIP("192.168.41.22")
	msg := announcement("Camera", 60, 8080, source.String())
	cache.Observe(iface, source, msg, f.now)
	var granted, revoked int
	active := false
	bridge.SetHostProjection(func(now time.Time) []LANService {
		return cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now)
	}, func(services []LANService) []dns.RR {
		if len(services) == 0 {
			if active {
				revoked++
				active = false
			}
			return nil
		}
		service := services[0]
		if len(services) != 1 || !service.Address.Equal(source) || service.Port != 8080 || service.Protocol != "tcp" {
			t.Fatalf("unexpected host endpoint: %v", services)
		}
		if !active {
			granted++
			active = true
		}
		return service.Records
	})
	project := func(now time.Time, want int) (added, gone []dns.RR) {
		t.Helper()
		rr, err := bridge.projection(now)
		if err != nil || len(rr) != want {
			t.Fatalf("projection=%d, err=%v, want=%d", len(rr), err, want)
		}
		return bridge.projectionDelta(rr)
	}
	added, gone := project(f.now.Add(time.Second), 4)
	if len(added) != 4 || len(gone) != 0 || granted != 1 {
		t.Fatalf("LAN service without Babel: added=%d gone=%d grants=%d", len(added), len(gone), granted)
	}
	view = bridgeRouteView(t, f.now, p535)
	added, gone = project(f.now.Add(2*time.Second), 8)
	if len(added) != 4 || len(gone) != 0 || granted != 1 {
		t.Fatalf("mesh route up changed LAN grant: added=%d gone=%d grants=%d", len(added), len(gone), granted)
	}
	view.Routes[0].Unreachable = true
	added, gone = project(f.now.Add(3*time.Second), 4)
	if len(added) != 0 || len(gone) != 4 || revoked != 0 {
		t.Fatalf("mesh route loss withdrew LAN: added=%d gone=%d LAN revokes=%d", len(added), len(gone), revoked)
	}
	goodbye := msg.Copy()
	for _, rr := range goodbye.Answer {
		rr.Header().Ttl = 0
	}
	cache.Observe(iface, source, goodbye, f.now.Add(4*time.Second))
	added, gone = project(f.now.Add(4*time.Second), 0)
	if len(added) != 0 || len(gone) != 4 || revoked != 1 {
		t.Fatalf("LAN goodbye did not revoke: added=%d gone=%d revokes=%d", len(added), len(gone), revoked)
	}
	for _, rr := range gone {
		if rr.Header().Ttl != 0 {
			t.Fatalf("LAN goodbye has positive TTL: %v", rr)
		}
	}
	if got := local.Snapshot(f.now.Add(4 * time.Second)); len(got) != 1 || got[0].Generation != 1 {
		t.Fatalf("LAN source modified signed catalog: %+v", got)
	}
}

func TestLANProjectionCoexistsWithNativePublisherOfSameServiceType(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p533, "default", nil, nil)
	appIP := net.ParseIP("10.42.2.2")
	bridge, err := newCatalogBridge(AppScope{AppID: "com.wendy.browse", AppIP: appIP, BridgeIndex: 8},
		catalog, testVIPs(t), func(string, Record) bool { return true }, func(Record) {}, func() localmesh.NodeSnapshot { return localmesh.NodeSnapshot{} })
	if err != nil {
		t.Fatal(err)
	}
	// A normal app responder enumerates its service type and claims its own
	// instance. The shared type must not hide another LAN instance.
	enumeration := &dns.Msg{MsgHdr: dns.MsgHdr{Response: true}, Answer: []dns.RR{
		&dns.PTR{Hdr: dns.RR_Header{Name: "_services._dns-sd._udp.local.", Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 60}, Ptr: "_http._tcp.local."},
	}}
	bridge.observeAppClaims(enumeration, appIP, 8, f.now)
	bridge.observeAppClaims(announcement("Native", 60, 8080, appIP.String()), appIP, 8, f.now)
	if bridge.appClaimsName("_http._tcp.local.") {
		t.Fatal("shared DNS-SD service type treated as app-owned")
	}
	if !bridge.appClaimsName("Native._http._tcp.local.") {
		t.Fatal("native instance claim was lost")
	}
	iface := lanTestInterface()
	source := net.ParseIP("192.168.41.22")
	cache := NewLANCache()
	cache.Observe(iface, source, announcement("Camera", 60, 8081, source.String()), f.now)
	cache.Observe(iface, source, announcement("Native", 60, 8082, source.String()), f.now)
	var grants []uint16
	bridge.SetHostProjection(func(now time.Time) []LANService {
		return cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now)
	}, func(services []LANService) []dns.RR {
		var records []dns.RR
		for _, service := range services {
			grants = append(grants, service.Port)
			records = append(records, service.Records...)
		}
		return records
	})
	records, err := bridge.projection(f.now.Add(time.Second))
	if err != nil || len(records) != 4 || len(grants) != 1 || grants[0] != 8081 {
		t.Fatalf("same-type LAN instance suppressed or native collision granted: records=%v grants=%v err=%v", records, grants, err)
	}
}

func TestLANProjectionWithdrawsGrantsDuringNativeClaimOverflow(t *testing.T) {
	f := newFixture(t)
	catalog, _ := f.newCatalog(t, p533, "default", nil, nil)
	bridge, err := newCatalogBridge(AppScope{AppID: "com.wendy.browse", AppIP: net.ParseIP("10.42.2.2"), BridgeIndex: 8}, catalog, testVIPs(t), func(string, Record) bool { return true }, func(Record) {}, emptyBridgeRouteView)
	if err != nil {
		t.Fatal(err)
	}
	iface := lanTestInterface()
	cache := NewLANCache()
	cache.Observe(iface, net.ParseIP("192.168.41.22"), announcement("Camera", 60, 8080, "192.168.41.22"), f.now)
	bridge.SetHostProjection(func(now time.Time) []LANService {
		return cache.Snapshot([]localmesh.PhysicalLANInterface{iface}, now)
	}, func(services []LANService) []dns.RR {
		if len(services) == 0 {
			return nil
		}
		return services[0].Records
	})
	if got, err := bridge.projection(f.now); err != nil || len(got) != 4 {
		t.Fatalf("initial records=%v err=%v", got, err)
	}
	bridge.claimsOverflowTill = f.now.Add(3 * time.Second)
	if got, err := bridge.projection(f.now.Add(time.Second)); err != nil || len(got) != 0 {
		t.Fatalf("overflow retained grant: records=%v err=%v", got, err)
	}
	if got, err := bridge.projection(f.now.Add(3 * time.Second)); err != nil || len(got) != 4 {
		t.Fatalf("claim expiry did not recover: records=%v err=%v", got, err)
	}
}
