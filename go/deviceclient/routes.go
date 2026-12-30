package deviceclient

import (
	"context"
	"net/netip"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"google.golang.org/grpc"
)

// AgentPreferLocal gives LAN and USB endpoints a short head start over
// the Cloud tunnel. Supply routing hints from discovery.Nearby or
// discovery.USBAddresses. Every path verifies the identity obtained from
// authenticated Cloud inventory, even if a local hint came from a different
// device. Context bounds setup only. The caller closes the returned channel.
func (c *Client) AgentPreferLocal(ctx context.Context, asset string, hints []netip.AddrPort) (*grpc.ClientConn, error) {
	identity, err := c.agentIdentity(ctx, asset)
	if err != nil {
		return nil, err
	}
	addresses := localAddresses(hints)
	agent, err := agentroute.PreferLocal(ctx, agentroute.LANBudget, agentroute.HeadStart, true,
		func(ctx context.Context) *grpcclient.AgentConnection {
			return agentroute.RaceLocal(ctx, addresses, func(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
				conn, err := grpcclient.ConnectIsolated(ctx, addr, &c.certificate, identity)
				if err != nil {
					return nil, err
				}
				return conn, agentroute.Probe(ctx, conn)
			})
		},
		func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return c.tunnelAgent(ctx, asset, 50052, identity)
		}, nil)
	if err != nil {
		return nil, err
	}
	return agent.Conn, nil
}

func localAddresses(hints []netip.AddrPort) []string {
	var out []string
	seen := map[netip.AddrPort]bool{}
	for _, ep := range hints {
		a := ep.Addr().Unmap()
		if !a.IsValid() || ep.Port() == 0 || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() {
			continue
		}
		if a.Is6() && a.IsLinkLocalUnicast() != (a.Zone() != "") {
			continue
		}
		ep = netip.AddrPortFrom(a, ep.Port())
		if seen[ep] {
			continue
		}
		seen[ep] = true
		out = append(out, ep.String())
		if len(out) == agentroute.CandidateLimit {
			break
		}
	}
	return out
}

// AgentAfterRestart waits up to one minute for a restarted agent over
// Cloud. The first inventory lookup binds all attempts to the same identity.
// The caller owns credentials, the old channel and the returned channel.
func (c *Client) AgentAfterRestart(ctx context.Context, asset string) (*grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(ctx, agentroute.RestartBudget)
	defer cancel()
	identity, err := c.agentIdentity(ctx, asset)
	if err != nil {
		return nil, err
	}
	agent, err := agentroute.AfterRestart(ctx, agentroute.RestartBudget, agentroute.RestartProbeBudget, time.Second, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return c.tunnelAgent(ctx, asset, 50052, identity)
	})
	if err != nil {
		return nil, err
	}
	return agent.Conn, nil
}
