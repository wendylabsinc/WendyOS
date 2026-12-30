package localmesh

import (
	"net/netip"
	"slices"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// HasLiteEndpoint checks an active Lite subscription against the immutable
// event-loop view without cloning the whole mesh once per watched reporter.
func (n *Node) HasLiteEndpoint(peer meshid.Device, port uint16) bool {
	v := n.view.Load()
	return n.Credentials != nil && v != nil && v.Self == n.Credentials.Device && v.HasLiteEndpoint(peer, port)
}

// HasLiteEndpoint checks the signed TLS endpoint and the selected, installed
// device route. During a handoff a retained origin may still forward traffic,
// but its own proof must remain live alongside the current manifest's proof.
func (v NodeSnapshot) HasLiteEndpoint(peer meshid.Device, port uint16) bool {
	if port == 0 || !v.Self.IsValid() || v.Self.IsOperator() || !peer.IsValid() || peer.IsOperator() || peer.Tenant() != v.Self.Tenant() || peer == v.Self {
		return false
	}
	now := time.Now()
	prefix := netip.PrefixFrom(peer.MeshAddress(), 128)
	principal := peer.Principal()
	valid := func(origin RouteOrigin) bool {
		proof := v.RouteProofs[origin]
		return origin.Prefix == prefix && v.RouteAuthorizations[origin] && proof.Principal == principal && proof.Deadline.After(now)
	}
	for _, r := range v.ForwardingRoutes {
		if r.Prefix != prefix || r.Local || r.Unreachable || r.Metric == babel.Infinity {
			continue
		}
		if !valid(RouteOrigin{Prefix: prefix, RouterID: r.RouterID, Seqno: r.Seqno}) || !slices.Contains(v.Routes, r) {
			continue
		}
		for i := range v.Devices {
			m := &v.Devices[i]
			if m.Owner != nil || m.Device != peer.UUID() || m.Withdraw || m.Platform != PlatformLite || !m.LeaseDeadline().After(now) || m.Route == nil || !valid(*m.Route) {
				continue
			}
			for _, ep := range m.AppEndpoints {
				if ep.Transport == AppTLS && ep.Port == port {
					return true
				}
			}
		}
	}
	return false
}
