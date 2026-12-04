//go:build linux || darwin

package localmesh

import (
	"net"
	"testing"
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
