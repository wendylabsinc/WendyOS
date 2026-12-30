package deviceclient

import (
	"net/netip"
	"slices"
	"testing"
)

func TestLocalAddressesRejectUnsafeHints(t *testing.T) {
	var hints []netip.AddrPort
	for _, ep := range []string{"127.0.0.1:50052", "[::ffff:127.0.0.1]:50052", "0.0.0.0:50052", "[::]:50052", "224.0.0.2:50052", "[fe80::1]:50052", "[fc00::1%en1]:50052", "192.168.1.2:0", "[fe80::1%en3]:50052", "192.168.1.2:50052", "[::ffff:192.168.1.2]:50052"} {
		hints = append(hints, netip.MustParseAddrPort(ep))
	}
	if got := localAddresses(hints); !slices.Equal(got, []string{"[fe80::1%en3]:50052", "192.168.1.2:50052"}) {
		t.Fatal(got)
	}
}
