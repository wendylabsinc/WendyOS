//go:build linux

package localmesh

import (
	"net/netip"
	"testing"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
)

func TestMeshPacketGateRejectsRawIPv4(t *testing.T) {
	destination := netip.MustParseAddr("fd45:b891:567f::42")
	n := &Node{forwardRoutes: []babel.Route{{Prefix: netip.PrefixFrom(destination, 128), Link: 7}}}
	packet := make([]byte, 40)
	packet[0] = 0x60
	copy(packet[24:], destination.AsSlice())
	authorizeTestPacket(n, packet)
	if !tunCarries(n, 7, packet) || tunCarries(n, 8, packet) || !linkAdmits(n, 7, packet) {
		t.Fatal("IPv6 payload did not follow its selected Babel route")
	}
	packet[0] = 0x45
	for _, address := range []string{"10.88.0.1", "8.8.8.8", "192.168.1.1"} {
		copy(packet[12:16], netip.MustParseAddr(address).AsSlice())
		copy(packet[16:20], netip.MustParseAddr(address).AsSlice())
		if tunCarries(n, 7, packet) || linkAdmits(n, 7, packet) {
			t.Fatalf("raw IPv4 %s admitted by the IPv6 mesh", address)
		}
	}
	for _, short := range [][]byte{nil, {0x60}, make([]byte, 39)} {
		if tunCarries(n, 7, short) || linkAdmits(n, 7, short) {
			t.Fatal("truncated packet admitted")
		}
	}
}

func authorizeTestPacket(n *Node, packet []byte) {
	src := netip.MustParseAddr("fd45:b891:567f::1")
	copy(packet[8:24], src.AsSlice())
	copy(packet[24:40], netip.MustParseAddr("fd45:b891:567f::42").AsSlice())
	n.ingressPaths.Store(&ingressPaths{{src, 7}: time.Now().Add(time.Minute)})
}

func TestIngressRequiresSignedFeasiblePath(t *testing.T) {
	n := new(Node)
	packet := make([]byte, 40)
	packet[0] = 0x60
	authorizeTestPacket(n, packet)
	if !linkAdmits(n, 7, packet) || linkAdmits(n, 8, packet) {
		t.Fatal("source authority crossed links")
	}
	for _, offset := range []int{8, 24} {
		copy(packet[offset:], netip.MustParseAddr("2001:db8::1").AsSlice())
		if linkAdmits(n, 7, packet) {
			t.Fatal("non-mesh endpoint passed")
		}
		authorizeTestPacket(n, packet)
	}
	packet[23]++
	if linkAdmits(n, 7, packet) {
		t.Fatal("unadvertised source passed")
	}
	packet[23]--
	n.ingressPaths.Store(&ingressPaths{{netip.AddrFrom16([16]byte(packet[8:24])), 7}: time.Now().Add(-time.Second)})
	if linkAdmits(n, 7, packet) {
		t.Fatal("expired proof passed")
	}
}
