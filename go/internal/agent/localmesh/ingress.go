package localmesh

import (
	"net/netip"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
)

type ingressPath struct {
	source netip.Addr
	link   babel.LinkID
}

type ingressPaths map[ingressPath]time.Time

// Build on the routing actor after commit. The packet readers never inspect
// the mutable Babel candidate table or take the directory lock.
func (n *Node) publishIngress(proofs map[RouteOrigin]RouteProof) {
	paths := make(ingressPaths)
	n.routing.engine.VisitUsableOrigins(func(id babel.RouterID, prefix netip.Prefix, seq uint16, link babel.LinkID) {
		proof, ok := proofs[RouteOrigin{RouterID: id, Prefix: prefix, Seqno: seq}]
		if ok && prefix.Bits() == 128 {
			paths[ingressPath{prefix.Addr(), link}] = proof.Deadline
		}
	})
	n.ingressPaths.Store(&paths)
}

func meshEndpoint(addr netip.Addr) bool {
	return meshid.MeshPrefix.Contains(addr) || meshoperator.Prefix.Contains(addr)
}

// Relayed packets need a feasible, signed route back on this exact link
// incarnation. The preferred outgoing route can be different.
func linkAdmits(n *Node, id babel.LinkID, packet []byte) bool {
	if len(packet) < 40 || packet[0]>>4 != 6 || id == 0 || !validIP(packet) {
		return false
	}
	src, dst := netip.AddrFrom16([16]byte(packet[8:24])), netip.AddrFrom16([16]byte(packet[24:40]))
	if !meshEndpoint(src) || !meshEndpoint(dst) {
		return false
	}
	paths := n.ingressPaths.Load()
	if paths == nil {
		return false
	}
	deadline, ok := (*paths)[ingressPath{src, id}]
	return ok && time.Now().Before(deadline)
}
