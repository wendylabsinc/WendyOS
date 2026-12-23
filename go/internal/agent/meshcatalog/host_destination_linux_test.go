//go:build linux

package meshcatalog

import (
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

// One physical LAN link (wlan0, index 3) next to loopback (1), an app bridge
// (9) and a Wendy Net link (7).
func testLANAdmission(scans *int) *lanAdmission {
	_, lan, _ := net.ParseCIDR("192.168.1.0/24")
	return &lanAdmission{
		scan: func() ([]localmesh.PhysicalLANInterface, error) {
			*scans++
			return []localmesh.PhysicalLANInterface{
				{Name: "wlan0", Index: 3, IP: net.ParseIP("192.168.1.16"), Net: lan},
				{Name: "wlan0", Index: 3, IP: net.ParseIP("fe80::5a8b:45b6:d77a:ab79")},
			}, nil
		},
		loopback: func(index int) bool { return index == 1 },
	}
}

func TestLANAdmissionAdmitsOnlyClientsOnThePhysicalLAN(t *testing.T) {
	scans := 0
	a := testLANAdmission(&scans)
	addr := netip.MustParseAddr
	for _, tt := range []struct {
		name    string
		local   netip.Addr
		ifindex int
		want    bool
	}{
		{"LAN client", addr("192.168.1.16"), 3, true},
		{"IPv4-mapped LAN client on a dual-stack listener", addr("::ffff:192.168.1.16"), 3, true},
		{"IPv6 link-local LAN client", addr("fe80::5a8b:45b6:d77a:ab79").WithZone("wlan0"), 3, true},
		{"loopback", addr("127.0.0.1"), 1, true},
		{"process on the host dialing its LAN address", addr("192.168.1.16"), 1, true},
		{"app dialing the host's LAN address", addr("192.168.1.16"), 9, false},
		{"app dialing its gateway", addr("10.24.4.1"), 9, false},
		{"Wendy Net peer", addr("fd45:b891:567f:49ea:9b70:ff43:a46f:e0c7"), 7, false},
		{"Wendy Net peer dialing the LAN address", addr("192.168.1.16"), 7, false},
		{"LAN client dialing a non-LAN address", addr("10.24.4.1"), 3, false},
		{"unknown ingress", addr("192.168.1.16"), 0, false},
	} {
		if got := a.admit(tt.local, tt.ifindex); got != tt.want {
			t.Errorf("%s: admitted = %v, want %v", tt.name, got, tt.want)
		}
	}
	if scans != 1 {
		t.Errorf("scanned the links %d times for one burst of connections, want 1", scans)
	}
}

func TestLANAdmissionRescansAfterLinksMayHaveChanged(t *testing.T) {
	scans := 0
	a := testLANAdmission(&scans)
	now := time.Now()
	a.now = func() time.Time { return now }
	a.admit(netip.MustParseAddr("192.168.1.16"), 3)
	now = now.Add(lanAdmissionRescan + time.Millisecond)
	a.admit(netip.MustParseAddr("192.168.1.16"), 3)
	if scans != 2 {
		t.Fatalf("scans = %d, want a rescan once the cache is stale", scans)
	}
}

// A failed scan refuses that connection but is not cached, so the next one
// scans again instead of being refused for a whole rescan period.
func TestLANAdmissionRetriesAFailedScan(t *testing.T) {
	scans := 0
	a := testLANAdmission(&scans)
	working := a.scan
	a.scan = func() ([]localmesh.PhysicalLANInterface, error) { scans++; return nil, errors.New("netlink busy") }
	if a.admit(netip.MustParseAddr("192.168.1.16"), 3) {
		t.Fatal("admitted while the links are unknown")
	}
	a.scan = working
	if !a.admit(netip.MustParseAddr("192.168.1.16"), 3) {
		t.Fatal("a failed scan kept refusing the LAN")
	}
}

func TestPhysicalLANAdmissionAdmitsLoopback(t *testing.T) {
	admit := PhysicalLANAdmission()
	for _, local := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		if !admit(netip.MustParseAddr(local), 1) {
			t.Errorf("loopback %s refused", local)
		}
	}
	if admit(netip.MustParseAddr("192.0.2.1"), 0) {
		t.Error("a client with no known ingress was admitted")
	}
}
