//go:build linux

package meshsession

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"testing"
)

func TestLANBindingRefreshPreservesOnlyIndeterminateInterfaces(t *testing.T) {
	wlan := net.Interface{Name: "wlan0", Index: 2, Flags: net.FlagUp | net.FlagRunning}
	eth := net.Interface{Name: "eth0", Index: 3, Flags: wlan.Flags}
	old := lanBinding{wlan.Name, wlan.Index, netip.MustParseAddr("192.0.2.3")}
	removed := lanBinding{eth.Name, eth.Index, netip.MustParseAddr("192.0.2.4")}
	newAddr := lanBinding{eth.Name, eth.Index, netip.MustParseAddr("192.0.2.5")}
	before := lanBindings{old: true, removed: true}
	uncertain := func(_ context.Context, iface net.Interface) ([]netip.Addr, error) {
		if iface.Index == wlan.Index {
			return nil, errors.New("temporary probe failure")
		}
		return []netip.Addr{newAddr.address}, nil
	}
	after := before.refresh(t.Context(), []net.Interface{wlan, eth}, uncertain)
	if !maps.Equal(after, lanBindings{old: false, newAddr: true}) {
		t.Fatalf("mixed poll: %v", after)
	}
	// Link down, interface replacement, or confirmed loss of eligibility retires
	// old sockets even if a different interface's observation is inconclusive.
	down := wlan
	down.Flags = 0
	replacement := wlan
	replacement.Index++
	for _, ifaces := range [][]net.Interface{nil, {down}, {replacement}} {
		if got := after.refresh(t.Context(), ifaces, func(context.Context, net.Interface) ([]netip.Addr, error) { return nil, errors.New("inconclusive") }); len(got) != 0 {
			t.Fatalf("retained removed interface: %v", got)
		}
	}
	if got := after.refresh(t.Context(), []net.Interface{wlan}, func(context.Context, net.Interface) ([]netip.Addr, error) { return nil, nil }); len(got) != 0 {
		t.Fatalf("retained confirmed removal: %v", got)
	}
}

func TestLANBindingRefreshHoldsListenersThroughOneIdlePoll(t *testing.T) {
	wlan := net.Interface{Name: "wlan0", Index: 2, Flags: net.FlagUp | net.FlagRunning}
	bound := lanBinding{wlan.Name, wlan.Index, netip.MustParseAddr("192.0.2.3")}
	idle := func(context.Context, net.Interface) ([]netip.Addr, error) { return nil, errLANLinkIdle }
	associated := func(context.Context, net.Interface) ([]netip.Addr, error) {
		return []netip.Addr{bound.address}, nil
	}
	// One poll that lands in a roam between access points keeps the sockets.
	held := lanBindings{bound: true}.refresh(t.Context(), []net.Interface{wlan}, idle)
	if !maps.Equal(held, lanBindings{bound: false}) {
		t.Fatalf("idle poll: %v", held)
	}
	if got := held.refresh(t.Context(), []net.Interface{wlan}, associated); !maps.Equal(got, lanBindings{bound: true}) {
		t.Fatalf("reassociated: %v", got)
	}
	if got := held.refresh(t.Context(), []net.Interface{wlan}, idle); len(got) != 0 {
		t.Fatalf("second idle poll retained the binding: %v", got)
	}
	// The same applies while the link is up without a carrier.
	noCarrier := wlan
	noCarrier.Flags = net.FlagUp
	unused := func(context.Context, net.Interface) ([]netip.Addr, error) {
		t.Fatal("observed an interface without a carrier")
		return nil, nil
	}
	held = lanBindings{bound: true}.refresh(t.Context(), []net.Interface{noCarrier}, unused)
	if !maps.Equal(held, lanBindings{bound: false}) {
		t.Fatalf("carrier lost: %v", held)
	}
	if got := held.refresh(t.Context(), []net.Interface{noCarrier}, unused); len(got) != 0 {
		t.Fatalf("second poll without a carrier retained the binding: %v", got)
	}
}
