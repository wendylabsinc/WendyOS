//go:build linux || darwin

package localmesh

import (
	"net"
	"testing"
	"time"
)

func TestTCPSocketInterface(t *testing.T) {
	ifaces := []net.Interface{{Index: 2, Name: "wlan0"}, {Index: 3, Name: "eth0"}}
	addresses := func(i *net.Interface) ([]net.Addr, error) {
		out := []net.Addr{&net.IPNet{IP: net.ParseIP("fe80::1")}}
		if i.Name == "wlan0" {
			out = append(out, &net.IPNet{IP: net.ParseIP("2001:db8::42")}, &net.IPNet{IP: net.ParseIP("192.0.2.2")})
		}
		return out, nil
	}
	for _, tc := range []struct{ ip, zone, want string }{
		{"2001:db8::42", "", "wlan0"},
		{"192.0.2.2", "", "wlan0"},
		{"fe80::1", "", ""},
		{"fe80::1", "eth0", "eth0"},
		{"fe80::1", "2", "wlan0"},
		{"2001:db8::42", "eth0", ""},
	} {
		addr := &net.TCPAddr{IP: net.ParseIP(tc.ip), Zone: tc.zone}
		if got := tcpSocketInterface(addr, ifaces, addresses); got != tc.want {
			t.Errorf("interface for %s = %q, want %q", addr, got, tc.want)
		}
	}
}

func TestLANCarrierReusesRecentClassification(t *testing.T) {
	old := classifyTCPLANCarrier
	t.Cleanup(func() { classifyTCPLANCarrier = old })
	calls := 0
	classifyTCPLANCarrier = func(string) string { calls++; return CarrierInfrastructureWiFi }
	name := "wlan-" + t.Name()
	for range 3 {
		if got := cachedLANCarrier(name); got != CarrierInfrastructureWiFi {
			t.Fatalf("carrier = %q", got)
		}
	}
	if calls != 1 {
		t.Fatalf("classified %d times, want 1", calls)
	}
	lanCarriers.Lock()
	lanCarriers.byName[name] = lanCarrierEntry{CarrierInfrastructureWiFi, time.Now().Add(-lanCarrierTTL)}
	lanCarriers.Unlock()
	cachedLANCarrier(name)
	if calls != 2 {
		t.Fatalf("stale classification was reused: %d calls", calls)
	}
}
