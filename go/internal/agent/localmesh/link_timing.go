package localmesh

import (
	"net/netip"

	"github.com/wendylabsinc/WendyOS/go/babel"
)

func babelLinkForPeer(p *nodePeer, local, peer netip.Addr) babel.Link {
	link := babel.Link{ID: p.id, Local: local, Peer: peer, Cost: p.cost, MaxPacket: DatagramLimit - 1}
	if p.transport == "nan" {
		// Live NAN data paths can miss several seconds of Hellos. The 1s
		// interval expires after 3.5s and tears down the NDP even when the
		// IHU is still current. Use the standard Babel interval.
		link.HelloInterval = babel.DefaultHelloInterval
		return link
	}
	switch p.link.(type) {
	case *streamNodeLink, *operatorRouterNodeLink:
		// BLE's reliable stream can queue control frames for several seconds.
		// The former 1s Hello expired after 3.5s, below observed 6.75s transmit gaps.
		// Use Babel's existing 4s default for framed router streams.
		link.HelloInterval = babel.DefaultHelloInterval
	}
	return link
}
